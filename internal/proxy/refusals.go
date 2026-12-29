package proxy

import (
	"bytes"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Refusals are the requests an Ask-mode proxy refused that an approval could
// admit. The proxy keeps them in memory only, bounded; the controller drains
// the list through the loopback control listener (the "refusals" op of
// GrantCLI) and files each one as an access request for a person to decide.
// Only names, methods, paths and SHA-256 digests are kept: never a query,
// body or header value.

// maxRefusals bounds the list; when it is full the oldest entry is dropped.
// maxRefusalPath leaves out requests with longer paths (a store keeps paths
// up to 4 KiB), so a full list stays well inside one control answer.
const (
	maxRefusals    = 128
	maxRefusalPath = 2048
)

// RefusalConnect is the Method of a refusal recorded before inspection: a
// tunnel to a host no rule or approval names. The proxy refuses it before
// any certificate or lookup, so only the host is known. Approving it admits
// the host; its requests are then refused (and recorded) one by one until
// an exact approval or a rule admits them.
const RefusalConnect = "CONNECT"

// Refusal is one refused request and how often it was seen.
type Refusal struct {
	// Request is the exact approval that would admit the request. A tunnel
	// refusal sets only Host and Method (RefusalConnect). A request whose
	// body was over 1 MiB has empty digests and ID: only a rule can admit it.
	Request ExactApproval `json:"request"`
	Count   int           `json:"count"`
	First   int64         `json:"first"`
	Last    int64         `json:"last"`
}

// Exact reports whether approving the refusal as it is admits exactly that
// request (an exact approval), rather than needing a rule.
func (r Refusal) Exact() bool { return r.Request.ID != "" }

type refusalBook struct {
	mu      sync.Mutex
	entries map[string]*Refusal
	now     func() time.Time
}

func newRefusalBook() *refusalBook {
	return &refusalBook{entries: map[string]*Refusal{}, now: time.Now}
}

func refusalKey(a ExactApproval) string {
	if a.ID != "" {
		return "exact:" + a.ID
	}
	return strings.Join([]string{"scope", a.Host, a.Method, a.Path}, "\x00")
}

func (b *refusalBook) add(a ExactApproval) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now().Unix()
	key := refusalKey(a)
	if e, ok := b.entries[key]; ok {
		e.Count++
		e.Last = now
		return
	}
	if len(b.entries) >= maxRefusals {
		oldest := ""
		for k, e := range b.entries {
			if oldest == "" || e.Last < b.entries[oldest].Last || (e.Last == b.entries[oldest].Last && k < oldest) {
				oldest = k
			}
		}
		delete(b.entries, oldest)
	}
	b.entries[key] = &Refusal{Request: a, Count: 1, First: now, Last: now}
}

// drain returns every refusal, oldest first, and empties the list.
func (b *refusalBook) drain() []Refusal {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Refusal, 0, len(b.entries))
	for _, e := range b.entries {
		out = append(out, *e)
	}
	b.entries = map[string]*Refusal{}
	sort.Slice(out, func(i, j int) bool {
		if out[i].First != out[j].First {
			return out[i].First < out[j].First
		}
		return refusalKey(out[i].Request) < refusalKey(out[j].Request)
	})
	return out
}

// recording reports whether refusals to host are worth recording: Ask mode
// is on and an approval could ever admit the host.
func (s *Server) recording(host string) bool {
	return s.Config.Approvals && s.Approvals != nil && s.approvable(host)
}

// noteTunnelRefusal records a tunnel refused before inspection. Only port 443
// can be approved. Nothing is looked up.
func (s *Server) noteTunnelRefusal(host, port string) {
	if port != "443" || !s.recording(host) {
		return
	}
	s.refusals.add(ExactApproval{Host: host, Method: RefusalConnect})
}

// noteRequestRefusal records an inspected request the rules and approvals
// refused. It reads up to 1 MiB of the body to hash it; the caller refuses
// the request and closes the body afterwards.
func (s *Server) noteRequestRefusal(host string, req *http.Request) {
	if !s.recording(host) || !approvalMethod(req.Method) || !approvalPath(req.URL.Path) || len(req.URL.Path) > maxRefusalPath {
		return
	}
	a := ExactApproval{Host: host, Method: req.Method, Path: req.URL.Path}
	if req.ContentLength <= maxApprovalBody {
		body, err := io.ReadAll(io.LimitReader(req.Body, maxApprovalBody+1))
		if err == nil && len(body) <= maxApprovalBody {
			a = ExactRequest(host, req, body)
		}
		req.Body = readCloser{io.MultiReader(bytes.NewReader(body), req.Body), req.Body}
	}
	s.refusals.add(a)
}
