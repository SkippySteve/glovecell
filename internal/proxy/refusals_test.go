package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type drained struct {
	Refusals []Refusal `json:"refusals"`
}

func drainRefusals(t *testing.T, p *Server) []Refusal {
	t.Helper()
	ctl := httptest.NewServer(p.ControlHandler())
	defer ctl.Close()
	old := grantControlURL
	grantControlURL = ctl.URL
	defer func() { grantControlURL = old }()
	var out bytes.Buffer
	if err := GrantCLI(context.Background(), strings.NewReader(`{"op":"refusals"}`+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var d drained
	if err := json.Unmarshal(out.Bytes(), &d); err != nil {
		t.Fatalf("%s: %v", out.String(), err)
	}
	return d.Refusals
}

// Ask mode: a refused request is recorded with digests only, and approving
// the recorded request as it is admits exactly that request on the next try.
// A tunnel to an unknown host is recorded by name, before any certificate or
// lookup.
func TestRefusalsRecordWhatApprovalWouldAdmit(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(protocolName[h2], func(t *testing.T) {
			c, store := approvalsHarness(t, Config{Approvals: true})
			client := c.client(t, h2)
			body := []byte(`{"q":"c2VjcmV0LWJvZHk"}`)
			send := func() int {
				t.Helper()
				req, _ := http.NewRequest("POST", "https://api.example.com/v2/search?q=c2VjcmV0LXF1ZXJ5", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, res.Body)
				res.Body.Close()
				return res.StatusCode
			}
			if status := send(); status != 403 {
				t.Fatalf("unapproved request: %d", status)
			}
			if status := send(); status != 403 {
				t.Fatalf("unapproved request again: %d", status)
			}
			if status := connectStatus(t, c, "unknown.example.org:443"); status != 403 {
				t.Fatalf("CONNECT unknown host: %d", status)
			}
			c.proxy.mu.Lock()
			minted := len(c.proxy.certs)
			c.proxy.mu.Unlock()
			got := drainRefusals(t, c.proxy)
			if len(got) != 2 {
				t.Fatalf("refusals: %+v", got)
			}
			var exact, tunnel Refusal
			for _, r := range got {
				if r.Request.Method == RefusalConnect {
					tunnel = r
				} else {
					exact = r
				}
			}
			if !exact.Exact() || exact.Count != 2 || exact.Request.Host != "api.example.com" || exact.Request.Path != "/v2/search" || exact.Request.Method != "POST" {
				t.Fatalf("exact refusal: %+v", exact)
			}
			if tunnel.Exact() || tunnel.Request.Host != "unknown.example.org" || tunnel.Count != 1 {
				t.Fatalf("tunnel refusal: %+v", tunnel)
			}
			raw, _ := json.Marshal(got)
			if strings.Contains(string(raw), "c2VjcmV0") {
				t.Fatalf("refusal list carries a query or body value: %s", raw)
			}
			if minted != 1 {
				// Only api.example.com (in the rules) got a leaf.
				t.Fatalf("leaf certificates: %d", minted)
			}
			if again := drainRefusals(t, c.proxy); len(again) != 0 {
				t.Fatalf("drain left %+v", again)
			}
			store.set(t, Approvals{Revision: 1, Requests: []ExactApproval{exact.Request}})
			if status := send(); status != 200 {
				t.Fatalf("approved refusal: %d", status)
			}
			if left := drainRefusals(t, c.proxy); len(left) != 0 {
				t.Fatalf("admitted request recorded as refused: %+v", left)
			}
		})
	}
}

// Nothing is recorded with approvals off, for hosts no approval may reach,
// for ports other than 443, or for requests an exact approval cannot name.
func TestRefusalsOnlyWhereApprovalCouldAdmit(t *testing.T) {
	c, _ := approvalsHarness(t, Config{})
	connectStatus(t, c, "unknown.example.org:443")
	if got := c.proxy.refusals.drain(); len(got) != 0 {
		t.Fatalf("recorded with approvals off: %+v", got)
	}
	c, _ = approvalsHarness(t, Config{
		Approvals:    true,
		Rules:        fixedRules,
		PrivateHosts: []string{"intranet.example.com"},
		Platform:     PlatformFloors{DenyAlways: []string{"*.floor.example.com"}},
	})
	for _, target := range []string{"api.anthropic.com:443", "github.com:443", "intranet.example.com:443", "a.b.floor.example.com:443", "unknown.example.org:8443", "UPPER.example.org:443", "203.0.113.7:443"} {
		connectStatus(t, c, target)
	}
	req, _ := http.NewRequest("TRACE", "https://api.example.com/v1/x", nil)
	c.proxy.noteRequestRefusal("api.example.com", req)
	if got := c.proxy.refusals.drain(); len(got) != 0 {
		t.Fatalf("recorded protected or unnamable refusals: %+v", got)
	}
}

// A body over 1 MiB is recorded without digests (only a rule can admit it),
// and the body the proxy read is put back.
func TestRefusalsLargeBody(t *testing.T) {
	c, _ := approvalsHarness(t, Config{Approvals: true})
	big := bytes.Repeat([]byte("a"), maxApprovalBody+10)
	req, _ := http.NewRequest("PUT", "https://api.example.com/v2/blob", io.NopCloser(bytes.NewReader(big)))
	req.ContentLength = -1
	c.proxy.noteRequestRefusal("api.example.com", req)
	rest, _ := io.ReadAll(req.Body)
	if !bytes.Equal(rest, big) {
		t.Fatalf("body not put back: %d bytes", len(rest))
	}
	got := c.proxy.refusals.drain()
	if len(got) != 1 || got[0].Exact() || got[0].Request.Path != "/v2/blob" || got[0].Request.Body != "" {
		t.Fatalf("large body refusal: %+v", got)
	}
}

// The list is bounded: the oldest entry goes when it is full.
func TestRefusalsBounded(t *testing.T) {
	b := newRefusalBook()
	now := time.Unix(1000, 0)
	b.now = func() time.Time { return now }
	for i := range maxRefusals + 5 {
		now = now.Add(time.Second)
		b.add(ExactApproval{Host: fmt.Sprintf("h%d.example.org", i), Method: RefusalConnect})
	}
	got := b.drain()
	if len(got) != maxRefusals || got[0].Request.Host != "h5.example.org" {
		t.Fatalf("%d refusals, oldest %s", len(got), got[0].Request.Host)
	}
}
