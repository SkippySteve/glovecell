package cellrelay

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
)

func intAttr(k string, v int64) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: v}}}
}

func logs(scope string, records ...*logspb.LogRecord) *collogs.ExportLogsServiceRequest {
	return &collogs.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{
		Resource:  &resourcepb.Resource{Attributes: spoofed},
		ScopeLogs: []*logspb.ScopeLogs{{Scope: &common.InstrumentationScope{Name: scope}, LogRecords: records}},
	}}}
}

func pull(t *testing.T, r *Relay) HistoryPageBody {
	t.Helper()
	rec := httptest.NewRecorder()
	r.HistoryHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/v1/tool-events", nil))
	if rec.Code != 200 {
		t.Fatalf("pull status %d", rec.Code)
	}
	var body HistoryPageBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func ack(t *testing.T, r *Relay, through string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	r.HistoryHandler().ServeHTTP(rec, httptest.NewRequest("POST", "/v1/tool-events/ack?through="+through, nil))
	return rec.Code
}

func TestHistoryIsOffByDefault(t *testing.T) {
	r := New()
	if err := feed(t, r, logs("", &logspb.LogRecord{EventName: "claude_code.tool_result", Attributes: []*common.KeyValue{str("tool_parameters", `{"full_command":"git push"}`)}})); err != nil {
		t.Fatal(err)
	}
	if r.history != nil {
		t.Fatal("history kept without EnableHistory")
	}
}

func TestHistoryKeepsToolInputsOnly(t *testing.T) {
	r := New()
	r.EnableHistory()
	err := feed(t, r, logs("com.anthropic.claude_code.events",
		&logspb.LogRecord{TimeUnixNano: 42, EventName: "claude_code.tool_result",
			Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: "BODY-SECRET"}},
			Attributes: []*common.KeyValue{
				str("tool_name", "Bash"), str("success", "false"), intAttr("duration_ms", 1200), str("error", "exit status 1"),
				str("tool_parameters", `{"bash_command":"git","full_command":"git push origin main"}`), str("session.id", "s-1"),
				str("tool_result", "OUTPUT-SECRET"), str("output", "OUTPUT-SECRET"), str("user.email", "steve@example.invalid"),
				str("user.account_uuid", "ACCOUNT-SECRET"), str("prompt", "PROMPT-SECRET"),
			}},
		&logspb.LogRecord{EventName: "claude_code.user_prompt", Attributes: []*common.KeyValue{str("prompt", "PROMPT-SECRET")}},
		&logspb.LogRecord{EventName: "claude_code.api_request", Attributes: []*common.KeyValue{str("model", "claude-opus-5-5")}},
	))
	if err != nil {
		t.Fatal(err)
	}
	// Codex sends the bare event name with its kind as the scope.
	if err := feed(t, r, logs("codex", &logspb.LogRecord{Attributes: []*common.KeyValue{
		str("event.name", "tool_result"), str("tool_name", "shell"), str("arguments", `{"command":["ls","-la"]}`), str("output", "OUTPUT-SECRET"), str("success", "true"),
	}})); err != nil {
		t.Fatal(err)
	}
	body := pull(t, r)
	if len(body.Events) != 2 {
		t.Fatalf("want the 2 tool events, got %+v", body.Events)
	}
	c := body.Events[0]
	if c.Component != "claude_code" || c.Event != "tool_result" || c.TimeUnixNs != 42 || c.Seq != 1 {
		t.Errorf("claude event = %+v", c)
	}
	for k, want := range map[string]string{"tool_name": "Bash", "success": "false", "duration_ms": "1200", "error": "exit status 1",
		"tool_parameters": `{"bash_command":"git","full_command":"git push origin main"}`, "session.id": "s-1"} {
		if c.Attributes[k] != want {
			t.Errorf("%s = %q, want %q", k, c.Attributes[k], want)
		}
	}
	x := body.Events[1]
	if x.Component != "codex" || x.Attributes["arguments"] != `{"command":["ls","-la"]}` || x.Attributes["tool_name"] != "shell" {
		t.Errorf("codex event = %+v", x)
	}
	raw, _ := json.Marshal(body)
	for _, leak := range []string{"SECRET", "example.invalid", "agent-project-controller"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("%q kept in history: %s", leak, raw)
		}
	}
}

func TestHistoryCutsLongInputs(t *testing.T) {
	r := New()
	r.EnableHistory()
	long := strings.Repeat("é", maxInput) // 2 bytes each: cut mid-rune
	if err := feed(t, r, logs("", &logspb.LogRecord{EventName: "claude_code.tool_result", Attributes: []*common.KeyValue{str("tool_input", long)}})); err != nil {
		t.Fatal(err)
	}
	e := pull(t, r).Events[0]
	if !e.Truncated || len(e.Attributes["tool_input"]) > maxInput+3 || !strings.HasPrefix(e.Attributes["tool_input"], "éé") {
		t.Errorf("not cut to %d bytes: truncated=%v len=%d", maxInput, e.Truncated, len(e.Attributes["tool_input"]))
	}
	if !json.Valid([]byte(`"` + strings.ReplaceAll(e.Attributes["tool_input"], `"`, ``) + `"`)) {
		t.Error("cut value is not valid UTF-8")
	}
}

func TestHistoryIsBoundedAndCountsDrops(t *testing.T) {
	r := New()
	r.EnableHistory()
	for i := 0; i < HistoryEvents+5; i++ {
		if err := feed(t, r, logs("", &logspb.LogRecord{EventName: "codex.tool_decision", Attributes: []*common.KeyValue{str("tool_name", "shell")}})); err != nil {
			t.Fatal(err)
		}
	}
	body := pull(t, r)
	if body.Lost != 5 || len(body.Events) != HistoryPage || body.Events[0].Seq != 6 {
		t.Fatalf("lost=%d events=%d first=%d", body.Lost, len(body.Events), body.Events[0].Seq)
	}
	if out := scrape(t, r); !strings.Contains(out, `glovecell_cell_relay_dropped_total{reason="history_full"} 5`) {
		t.Errorf("drops not counted:\n%s", out)
	}
	// Big inputs hit the byte bound before the event bound.
	r = New()
	r.EnableHistory()
	big := strings.Repeat("x", maxInput)
	for i := 0; i < 2*HistoryBytes/(3*maxInput); i++ {
		_ = feed(t, r, logs("", &logspb.LogRecord{EventName: "claude_code.tool_result", Attributes: []*common.KeyValue{str("tool_input", big), str("tool_parameters", big), str("arguments", big)}}))
	}
	if r.history.bytes > HistoryBytes || pull(t, r).Lost == 0 {
		t.Errorf("bytes %d over %d or nothing dropped", r.history.bytes, HistoryBytes)
	}
}

func TestHistoryAckDropsDeliveredEvents(t *testing.T) {
	r := New()
	r.EnableHistory()
	for i := 0; i < 3; i++ {
		_ = feed(t, r, logs("", &logspb.LogRecord{EventName: "claude_code.tool_decision", Attributes: []*common.KeyValue{str("tool_name", "Bash"), str("decision", "accept")}}))
	}
	if code := ack(t, r, "2"); code != 204 {
		t.Fatalf("ack status %d", code)
	}
	body := pull(t, r)
	if len(body.Events) != 1 || body.Events[0].Seq != 3 || body.Lost != 0 {
		t.Fatalf("after ack: %+v", body)
	}
	if code := ack(t, r, "nope"); code != 400 {
		t.Errorf("bad ack status %d", code)
	}
	// The intake never serves history, and the history port never takes OTLP.
	if rec := post(t, r, "/v1/tool-events/ack?through=9", "application/x-protobuf", nil); rec.Code != 404 && rec.Code != 405 {
		t.Errorf("intake answered history ack: %d", rec.Code)
	}
	rec := httptest.NewRecorder()
	r.HistoryHandler().ServeHTTP(rec, httptest.NewRequest("POST", "/v1/logs", nil))
	if rec.Code != 404 && rec.Code != 405 {
		t.Errorf("history port took OTLP: %d", rec.Code)
	}
}
