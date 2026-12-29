package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/proxy"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/store"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const askNamespace = "apc-aaaaaaaa111122223333444444444444"

type wakes struct {
	mu    sync.Mutex
	cells []string
}

func (w *wakes) Changed(cell string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cells = append(w.cells, cell)
}

func (w *wakes) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.cells)
}

// askFixture is newDBFixture with Ask mode switched on and project-a running
// in its namespace with a proxy policy that has approvals on (approvals) or
// off.
func askFixture(t *testing.T, st store.Store, approvals bool) (*dbFixture, *wakes) {
	t.Helper()
	f := newDBFixture(t, st, approverG)
	w := &wakes{}
	f.s.Database.Ask, f.s.Database.Changes = true, w
	ctx := context.Background()
	obj := &api.ProjectWorkspace{}
	if err := f.s.Client.Get(ctx, types.NamespacedName{Namespace: "control", Name: "project-a"}, obj); err != nil {
		t.Fatal(err)
	}
	obj.Status.Namespace, obj.Status.Phase = askNamespace, api.PhaseReady
	if err := f.s.Client.Update(ctx, obj); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(proxy.Config{Approvals: approvals, PrivateHosts: []string{"intranet.example.com"}})
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: askNamespace, Name: "proxy-policy", Labels: map[string]string{api.OwnerLabel: string(projectA)}}, Data: map[string]string{"policy.json": string(raw)}}
	if err := f.s.Client.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: askNamespace, Name: "proxy-0", Labels: map[string]string{api.OwnerLabel: string(projectA), "projects.agentwork.dev/role": "proxy"}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	if err := f.s.Client.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	return f, w
}

const rulesPath = "/api/v1/workspaces/project-a/egress-rules"

func TestEgressRulesNeedAskModeAndAnApprover(t *testing.T) {
	dbBackends(t, func(t *testing.T, st store.Store) {
		f, woke := askFixture(t, st, true)
		rule := `{"kind":"path","host":"Docs.Example.org","path":"/guides/**","methods":["get"],"expires":"7d","reason":"docs"}`
		for _, as := range []string{"victor", "bearer", "basic"} {
			if rec := f.do(as, "POST", rulesPath, rule); rec.Code != http.StatusForbidden {
				t.Fatalf("%s added a rule: %d %s", as, rec.Code, rec.Body.String())
			}
		}
		for body, why := range map[string]string{
			`{"kind":"path","host":"docs.example.org","path":"/x","expires":"2d"}`:              "expiry not offered",
			`{"kind":"github-repo","host":"github.com","expires":"1d"}`:                         "kind not offered",
			`{"kind":"wildcard","host":"*.anthropic.com","expires":"1d"}`:                       "provider domain",
			`{"kind":"domain","host":"api.anthropic.com","expires":"1d"}`:                       "provider host",
			`{"kind":"domain","host":"github.com","expires":"1d"}`:                              "GitHub",
			`{"kind":"domain","host":"intranet.example.com","expires":"permanent"}`:             "private host",
			`{"kind":"wildcard","host":"*.com","expires":"1d"}`:                                 "public suffix",
			`{"kind":"path","host":"docs.example.org","path":"/a/../b","expires":"1d"}`:         "dot segment",
			`{"kind":"path","host":"docs.example.org","path":"/x","expires":"1d","extra":true}`: "unknown field",
		} {
			if rec := f.do("alice", "POST", rulesPath, body); rec.Code != http.StatusBadRequest {
				t.Fatalf("%s accepted: %d %s", why, rec.Code, rec.Body.String())
			}
		}
		if woke.count() != 0 {
			t.Fatal("controller woken for refused rules")
		}
		before := time.Now()
		rec := f.do("alice", "POST", rulesPath, rule)
		if rec.Code != http.StatusCreated {
			t.Fatal(rec.Code, rec.Body.String())
		}
		var added struct {
			Rule store.EgressRule `json:"rule"`
			Text string           `json:"text"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &added); err != nil {
			t.Fatal(err)
		}
		r := added.Rule
		if r.Grant.Host != "docs.example.org" || r.Grant.Path != "/guides/**" || strings.Join(r.Grant.Methods, ",") != "GET" || r.CreatedBy != "https://id.example.com#alice" || r.ExpiresAt == nil {
			t.Fatalf("rule: %+v", r)
		}
		if d := r.ExpiresAt.Sub(before); d < 7*24*time.Hour-time.Minute || d > 7*24*time.Hour+time.Minute {
			t.Fatal("expiry", d)
		}
		if added.Text == "" || woke.count() != 1 {
			t.Fatal("text or wake missing", added.Text, woke.count())
		}
		if rec = f.do("alice", "POST", rulesPath, `{"kind":"wildcard","host":"*.cdn.example.io","apex":true,"anyMethod":true,"expires":"permanent"}`); rec.Code != http.StatusCreated {
			t.Fatal(rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"grant"`) || strings.Contains(rec.Body.String(), `"expiresAt"`) {
			t.Fatal("permanent rule has an expiry", rec.Body.String())
		}

		list := func(query string) []store.EgressRule {
			t.Helper()
			rec := f.do("victor", "GET", rulesPath+query, "")
			if rec.Code != 200 {
				t.Fatal(rec.Code, rec.Body.String())
			}
			var out struct {
				Rules []struct {
					Rule store.EgressRule `json:"rule"`
				} `json:"rules"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			var rules []store.EgressRule
			for _, x := range out.Rules {
				rules = append(rules, x.Rule)
			}
			return rules
		}
		if got := list(""); len(got) != 2 {
			t.Fatalf("listed %+v", got)
		}
		if rec = f.do("alice", "GET", "/api/v1/workspaces/project-b/egress-rules", ""); rec.Code != 200 || strings.Contains(rec.Body.String(), "docs.example.org") {
			t.Fatal("another project's rules listed", rec.Code, rec.Body.String())
		}
		if rec = f.do("victor", "DELETE", rulesPath+"/"+itoa(r.ID), ""); rec.Code != http.StatusForbidden {
			t.Fatal("revoked without the approver group", rec.Code)
		}
		if rec = f.do("alice", "DELETE", "/api/v1/workspaces/project-b/egress-rules/"+itoa(r.ID), ""); rec.Code != http.StatusNotFound {
			t.Fatal("revoked through another project", rec.Code, rec.Body.String())
		}
		if rec = f.do("alice", "DELETE", rulesPath+"/"+itoa(r.ID), `{"reason":"done"}`); rec.Code != 200 {
			t.Fatal(rec.Code, rec.Body.String())
		}
		if rec = f.do("alice", "DELETE", rulesPath+"/"+itoa(r.ID), ""); rec.Code != http.StatusConflict {
			t.Fatal("revoked twice", rec.Code, rec.Body.String())
		}
		if got := list(""); len(got) != 1 || got[0].ID == r.ID {
			t.Fatalf("after revoke %+v", got)
		}
		if got := list("?include=revoked"); len(got) != 2 {
			t.Fatalf("with revoked %+v", got)
		}
		if woke.count() != 3 {
			t.Fatal("wakes", woke.count())
		}
	})
}

func TestEgressRulesRefusedOutsideAskMode(t *testing.T) {
	f, _ := askFixture(t, store.NewMemory(), false)
	rule := `{"kind":"domain","host":"docs.example.org","expires":"1d"}`
	if rec := f.do("alice", "POST", rulesPath, rule); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "not in Ask mode") {
		t.Fatal("rule added to a project not in Ask mode", rec.Code, rec.Body.String())
	}
	f.s.Database.Ask = false
	if rec := f.do("alice", "POST", rulesPath, rule); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "EGRESS_APPROVALS_ENABLED") {
		t.Fatal("rule added with Ask mode switched off", rec.Code, rec.Body.String())
	}
	f = newDBFixture(t, nil, approverG)
	if rec := f.do("alice", "POST", rulesPath, rule); rec.Code != http.StatusServiceUnavailable {
		t.Fatal("rule added without a database", rec.Code, rec.Body.String())
	}
}

func TestAskLevelOnlyWithTheSwitch(t *testing.T) {
	e := levelEnv(t)
	supported := func() profileView {
		t.Helper()
		rec := e.do("GET", "/api/v1/access-profiles", "")
		var out []profileView
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(rec.Code, err)
		}
		for _, p := range out {
			if p.Name == "ask" {
				return p
			}
		}
		t.Fatal("ask profile not listed")
		return profileView{}
	}
	if p := supported(); p.ProjectSupported || !strings.Contains(p.Reason, "EGRESS_APPROVALS_ENABLED") {
		t.Fatalf("ask without the switch: %+v", p)
	}
	e.s.Database = &Database{Store: store.NewMemory(), Ask: true}
	if p := supported(); !p.ProjectSupported {
		t.Fatalf("ask with the switch: %+v", p)
	}
	if !slices.Contains(e.s.projectLevels(), api.AccessLevelAsk) {
		t.Fatal("ask level missing")
	}
	e.s.Database = &Database{Ask: true}
	if slices.Contains(e.s.projectLevels(), api.AccessLevelAsk) {
		t.Fatal("ask level offered without a store")
	}
}

// refusalProxy answers the "refusals" op as the project proxy does.
type refusalProxy struct {
	mu     sync.Mutex
	answer string
	calls  []string
	fail   bool
}

func (p *refusalProxy) exec(_ context.Context, ns, pod, container string, _ []string, stdin io.Reader, stdout, _ io.Writer) error {
	line, _ := bufio.NewReader(stdin).ReadString('\n')
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, ns+"/"+pod+"/"+container+" "+strings.TrimSpace(line))
	if p.fail {
		return errors.New("exit 1")
	}
	_, err := io.WriteString(stdout, p.answer)
	return err
}

func TestRefusalCollectorFilesRequests(t *testing.T) {
	dbBackends(t, func(t *testing.T, st store.Store) {
		f, _ := askFixture(t, st, true)
		exact := proxy.NewExactApproval("api.example.com", "POST", "/v2/search", strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64))
		refusals := []proxy.Refusal{
			{Request: exact, Count: 2},
			{Request: proxy.ExactApproval{Host: "unknown.example.org", Method: proxy.RefusalConnect}, Count: 1},
			{Request: proxy.ExactApproval{Host: "api.example.com", Method: "PUT", Path: "/v2/blob"}, Count: 1},
		}
		raw, _ := json.Marshal(map[string]any{"refusals": refusals})
		px := &refusalProxy{answer: string(raw)}
		c := &RefusalCollector{Server: f.s, Exec: px.exec}
		ctx := context.Background()
		c.collect(ctx)
		if len(px.calls) != 1 || px.calls[0] != askNamespace+`/proxy-0/proxy {"op":"refusals"}` {
			t.Fatalf("exec calls: %q", px.calls)
		}
		pending, err := st.Requests(ctx, string(projectA), store.RequestFilter{State: "pending"})
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 2 {
			t.Fatalf("pending: %+v", pending)
		}
		for _, r := range pending {
			if r.RequestedBy != RefusalRequester || r.Target.Scheme != "https" || r.Target.Port != 443 {
				t.Fatalf("request: %+v", r)
			}
			switch r.Target.Host {
			case "unknown.example.org":
				if r.Target.Method != proxy.RefusalConnect || r.Target.Path != "/" || r.Target.Fingerprint != "" {
					t.Fatalf("tunnel request: %+v", r.Target)
				}
			case "api.example.com":
				q, b, h, ok := store.ParseExactFingerprint(r.Target.Fingerprint)
				if !ok || q != exact.Query || b != exact.Body || h != exact.Headers || r.Target.Path != "/v2/search" {
					t.Fatalf("exact request: %+v", r.Target)
				}
			}
		}
		// The same refusals again count as observations, not new requests.
		c.collect(ctx)
		if again, _ := st.Requests(ctx, string(projectA), store.RequestFilter{State: "pending"}); len(again) != 2 {
			t.Fatalf("duplicates: %+v", again)
		}
		// An unreadable or failed answer files nothing.
		px.answer = `{"refusals":`
		c.collect(ctx)
		px.fail = true
		c.collect(ctx)
		if again, _ := st.Requests(ctx, string(projectA), store.RequestFilter{}); len(again) != 2 {
			t.Fatalf("filed from a broken answer: %+v", again)
		}
	})
}

func TestRefusalCollectorSkipsWhenOff(t *testing.T) {
	f, _ := askFixture(t, store.NewMemory(), false)
	px := &refusalProxy{answer: `{"refusals":[]}`}
	c := &RefusalCollector{Server: f.s, Exec: px.exec}
	c.collect(context.Background())
	if len(px.calls) != 0 {
		t.Fatal("pulled from a project not in Ask mode", px.calls)
	}
	f, _ = askFixture(t, store.NewMemory(), true)
	f.s.Database.Ask = false
	c = &RefusalCollector{Server: f.s, Exec: px.exec}
	c.collect(context.Background())
	if len(px.calls) != 0 {
		t.Fatal("pulled with Ask mode switched off", px.calls)
	}
}

// A decision or revocation wakes the controller so the proxy's approvals
// document follows within seconds; a denial changes nothing there.
func TestDecisionsWakeTheController(t *testing.T) {
	f, woke := askFixture(t, store.NewMemory(), true)
	denied := f.createRequest("bearer", "project-a", "/denied")
	if rec := f.do("alice", "POST", requestPath("project-a", denied.ID, "/decision"), `{"decision":"deny"}`); rec.Code != 200 || woke.count() != 0 {
		t.Fatal("deny", rec.Code, woke.count())
	}
	r := f.createRequest("bearer", "project-a", "/left-pad")
	rec := f.do("alice", "POST", requestPath("project-a", r.ID, "/decision"), `{"decision":"approve"}`)
	var out struct {
		Approval store.Approval `json:"approval"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || woke.count() != 1 {
		t.Fatal("approve", rec.Code, rec.Body.String(), woke.count())
	}
	if rec = f.do("alice", "DELETE", "/api/v1/workspaces/project-a/approvals/"+itoa(out.Approval.ID), ""); rec.Code != 200 || woke.count() != 2 {
		t.Fatal("revoke", rec.Code, rec.Body.String(), woke.count())
	}
}
