package cellrelay

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
)

// Tool history: when switched on, the relay also keeps the
// inputs of the worker agents' tool calls (the command, its arguments, the
// file path), whether they succeeded and the error text, in a bounded list in
// memory. A puller installed by the chart reads the list on HistoryAddress
// (network policy: that puller only), forwards it, then acknowledges, and the
// relay drops what was acknowledged. Nothing is written to disk and nothing
// leaves the cell by push.
//
// Still never kept: tool output, prompts, model responses, file contents
// returned by tools, user or account identifiers, and the sender's resource
// attributes. The cell's identity is the puller's own discovery (the proxy
// pod's namespace), never a value the worker sends.
const (
	// HistoryEnv set to "on" switches tool history on (the controller sets it
	// on the relay container when a puller is configured).
	HistoryEnv = "CELL_TOOL_HISTORY"
	// HistoryAddress serves the tool history to the puller only.
	HistoryAddress = ":9466"
	// HistoryEvents and HistoryBytes bound the events held between pulls;
	// past either, the oldest are dropped and counted.
	HistoryEvents = 1000
	HistoryBytes  = 2 << 20
	// HistoryPage and historyPageBytes bound one pull. The relay's memory
	// limit (64Mi) holds the list, one page and the intake's decoding.
	HistoryPage      = 200
	historyPageBytes = 1 << 20
	// maxInput bounds one input attribute (a command or its arguments).
	maxInput = 8 << 10
)

// historyEvents are the tool events kept, by agent event name.
var historyEvents = map[string]bool{"tool_result": true, "tool_decision": true}

// historyKeys are the attributes kept from a tool event and the longest value
// kept for each. Longer values are cut and marked with "truncated".
// session.id and conversation.id are random per agent session; the agent view
// groups commands by them.
var historyKeys = map[string]int{
	// Both agents.
	"tool_name": 128, "success": 8, "duration_ms": 32, "decision": 32, "source": 64, "decision_type": 32, "decision_source": 64,
	"error": 1024, "event.timestamp": 64,
	// Claude Code (OTEL_LOG_TOOL_DETAILS=1): the call's input.
	"tool_parameters": maxInput, "tool_input": maxInput, "session.id": 64,
	// Codex: the call's input.
	"arguments": maxInput, "call_id": 128, "conversation.id": 64,
}

// HistoryEvent is one kept tool event.
type HistoryEvent struct {
	Seq        uint64            `json:"seq"`
	TimeUnixNs uint64            `json:"timeUnixNano,omitempty"`
	Component  string            `json:"component"`
	Event      string            `json:"event"`
	Attributes map[string]string `json:"attributes"`
	Truncated  bool              `json:"truncated,omitempty"`
	size       int
}

// History is the bounded list of tool events not yet acknowledged.
type History struct {
	mu     sync.Mutex
	events []HistoryEvent
	bytes  int
	next   uint64
	lost   uint64 // dropped since the last acknowledgement
	onDrop func()
}

func newHistory(onDrop func()) *History { return &History{next: 1, onDrop: onDrop} }

func (h *History) add(e HistoryEvent) {
	e.size = 64 + len(e.Component) + len(e.Event)
	for k, v := range e.Attributes {
		e.size += len(k) + len(v)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e.Seq = h.next
	h.next++
	h.events = append(h.events, e)
	h.bytes += e.size
	for len(h.events) > HistoryEvents || h.bytes > HistoryBytes {
		h.bytes -= h.events[0].size
		h.events[0] = HistoryEvent{}
		h.events = h.events[1:]
		h.lost++
		if h.onDrop != nil {
			h.onDrop()
		}
	}
}

// page returns up to HistoryPage events not yet acknowledged, oldest first,
// and how many were dropped unread since the last acknowledgement.
func (h *History) page() ([]HistoryEvent, uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n, size := 0, 0
	for n < len(h.events) && n < HistoryPage && (n == 0 || size+h.events[n].size <= historyPageBytes) {
		size += h.events[n].size
		n++
	}
	return append([]HistoryEvent(nil), h.events[:n]...), h.lost
}

// ack drops every event up to and including seq.
func (h *History) ack(seq uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	i := 0
	for i < len(h.events) && h.events[i].Seq <= seq {
		h.bytes -= h.events[i].size
		h.events[i] = HistoryEvent{}
		i++
	}
	h.events = h.events[i:]
	h.lost = 0
}

// keepHistory records one tool event's kept attributes.
func (r *Relay) keepHistory(scope, name string, record []byte) error {
	if r.history == nil {
		return nil
	}
	comp, event := component(name)
	if comp == "" {
		comp, _ = component(scope + ".x")
		event = name
	}
	if comp == "" || !historyEvents[event] {
		return nil
	}
	e := HistoryEvent{Component: comp, Event: event, Attributes: map[string]string{}}
	err := each(record, func(f field) error {
		switch {
		case f.num == 1 && f.typ == protowire.Fixed64Type: // time_unix_nano
			e.TimeUnixNs = f.u
		case f.num == 11 && f.typ == protowire.Fixed64Type && e.TimeUnixNs == 0: // observed_time_unix_nano
			e.TimeUnixNs = f.u
		case f.num == 6 && f.typ == protowire.BytesType: // attributes
			key, value, cut := historyAttr(f.bytes)
			if _, seen := e.Attributes[key]; key != "" && !seen {
				e.Attributes[key] = value
				e.Truncated = e.Truncated || cut
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.history.add(e)
	return nil
}

// historyAttr reads one KeyValue if its key is kept: a string (cut to the
// key's limit), bool or int value. Other kinds are skipped.
func historyAttr(b []byte) (string, string, bool) {
	var key string
	var value []byte
	if each(b, func(kv field) error {
		switch {
		case kv.num == 1 && kv.typ == protowire.BytesType:
			key = string(kv.bytes)
		case kv.num == 2 && kv.typ == protowire.BytesType:
			value = kv.bytes
		}
		return nil
	}) != nil {
		return "", "", false
	}
	limit, ok := historyKeys[key]
	if !ok || value == nil {
		return "", "", false
	}
	out, cut := "", false
	_ = each(value, func(av field) error {
		switch {
		case av.num == 1 && av.typ == protowire.BytesType: // string_value
			s := av.bytes
			if len(s) > limit {
				s, cut = s[:limit], true
			}
			out = strings.ToValidUTF8(string(s), string(utf8.RuneError))
		case av.num == 2 && av.typ == protowire.VarintType: // bool_value
			out = strconv.FormatBool(av.u != 0)
		case av.num == 3 && av.typ == protowire.VarintType: // int_value
			out = strconv.FormatInt(int64(av.u), 10)
		}
		return nil
	})
	return key, out, cut
}

// HistoryPageBody is what GET /v1/tool-events returns.
type HistoryPageBody struct {
	Events []HistoryEvent `json:"events"`
	// Lost counts events dropped unread (the list was full) since the last
	// acknowledgement.
	Lost uint64 `json:"lost"`
}

// HistoryHandler serves the puller: GET /v1/tool-events returns the oldest
// unacknowledged events; POST /v1/tool-events/ack?through=SEQ drops them.
// A single puller is assumed: two would each get every event once.
func (r *Relay) HistoryHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/tool-events", func(w http.ResponseWriter, _ *http.Request) {
		events, lost := r.history.page()
		if events == nil {
			events = []HistoryEvent{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(HistoryPageBody{Events: events, Lost: lost})
	})
	mux.HandleFunc("POST /v1/tool-events/ack", func(w http.ResponseWriter, req *http.Request) {
		seq, err := strconv.ParseUint(req.URL.Query().Get("through"), 10, 64)
		if err != nil {
			http.Error(w, "through=SEQ required", http.StatusBadRequest)
			return
		}
		r.history.ack(seq)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	return mux
}

// EnableHistory switches tool history on for this relay.
func (r *Relay) EnableHistory() {
	r.history = newHistory(func() { r.dropped.WithLabelValues("history_full").Inc() })
	r.dropped.WithLabelValues("history_full")
}
