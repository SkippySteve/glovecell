package toolhistory

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/cellrelay"
)

func strAttr(k, v string) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: v}}}
}

// relayWith returns a real relay with history on, fed n Bash tool results,
// serving its history handler.
func relayWith(t *testing.T, n int) (*cellrelay.Relay, *httptest.Server) {
	t.Helper()
	r := cellrelay.New()
	r.EnableHistory()
	intake := httptest.NewServer(r.Intake())
	t.Cleanup(intake.Close)
	records := []*logspb.LogRecord{}
	for i := 0; i < n; i++ {
		records = append(records, &logspb.LogRecord{
			TimeUnixNano: uint64(1000 + i), EventName: "claude_code.tool_result",
			Attributes: []*common.KeyValue{strAttr("tool_name", "Bash"), strAttr("success", "true"), strAttr("tool_parameters", `{"full_command":"echo `+strconv.Itoa(i)+`"}`),
				{Key: "duration_ms", Value: &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: 12}}}},
		})
	}
	req := &collogs.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{ScopeLogs: []*logspb.ScopeLogs{{LogRecords: records}}}}}
	body, _ := proto.Marshal(req)
	res, err := http.Post(intake.URL+"/v1/logs", "application/x-protobuf", strings.NewReader(string(body)))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("intake: %v %v", err, res)
	}
	res.Body.Close()
	history := httptest.NewServer(r.HistoryHandler())
	t.Cleanup(history.Close)
	return r, history
}

type sink struct {
	mu       sync.Mutex
	requests []*collogs.ExportLogsServiceRequest
	status   int
	headers  http.Header
}

func (s *sink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.headers = r.Header.Clone()
	if s.status != 0 {
		w.WriteHeader(s.status)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req collogs.ExportLogsServiceRequest
	if r.URL.Path != "/v1/logs" || r.Header.Get("Content-Type") != "application/x-protobuf" || proto.Unmarshal(body, &req) != nil {
		w.WriteHeader(400)
		return
	}
	s.requests = append(s.requests, &req)
}

func (s *sink) records() []*logspb.LogRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []*logspb.LogRecord{}
	for _, r := range s.requests {
		for _, rl := range r.ResourceLogs {
			for _, sl := range rl.ScopeLogs {
				out = append(out, sl.LogRecords...)
			}
		}
	}
	return out
}

func puller(t *testing.T, endpoint string, relays ...*httptest.Server) *Puller {
	t.Helper()
	cells := []Cell{}
	port := 0
	for i, relay := range relays {
		host, p, _ := net.SplitHostPort(strings.TrimPrefix(relay.URL, "http://"))
		port, _ = strconv.Atoi(p)
		cells = append(cells, Cell{Namespace: "apc-cell" + strconv.Itoa(i), Pod: "proxy-0", Address: host})
	}
	if len(relays) > 1 {
		t.Fatal("one relay per puller in these tests: they share one port")
	}
	p := New(endpoint, func(context.Context) ([]Cell, error) { return cells, nil })
	p.Port = port
	return p
}

func TestPullerForwardsAndAcknowledges(t *testing.T) {
	_, relay := relayWith(t, 250) // more than one page
	out := &sink{}
	endpoint := httptest.NewServer(out)
	defer endpoint.Close()
	p := puller(t, endpoint.URL+"/", relay)
	p.Headers.Set("Authorization", "Bearer test")
	p.Round(context.Background())

	records := out.records()
	if len(records) != 250 {
		t.Fatalf("forwarded %d of 250", len(records))
	}
	first := records[0]
	if first.EventName != "claude_code.tool_result" || first.TimeUnixNano != 1000 || first.Body.GetStringValue() != "claude_code.tool_result" {
		t.Errorf("record = %v", first)
	}
	attrs := map[string]*common.AnyValue{}
	for _, kv := range first.Attributes {
		attrs[kv.Key] = kv.Value
	}
	if attrs["tool_parameters"].GetStringValue() != `{"full_command":"echo 0"}` || attrs["duration_ms"].GetIntValue() != 12 || attrs["event.name"].GetStringValue() != "tool_result" {
		t.Errorf("attributes = %v", attrs)
	}
	res := out.requests[0].ResourceLogs[0].Resource.Attributes
	got := map[string]string{}
	for _, kv := range res {
		got[kv.Key] = kv.Value.GetStringValue()
	}
	if got["service.name"] != "claude-code" || got["glovecell.cell"] != "apc-cell0" || got["k8s.namespace.name"] != "apc-cell0" {
		t.Errorf("resource = %v", got)
	}
	if out.headers.Get("Authorization") != "Bearer test" {
		t.Error("export headers not sent")
	}
	// Acknowledged: the next round sends nothing again.
	p.Round(context.Background())
	if n := len(out.records()); n != 250 {
		t.Fatalf("events sent twice: %d", n)
	}
}

func TestPullerKeepsEventsWhenExportFails(t *testing.T) {
	_, relay := relayWith(t, 3)
	out := &sink{status: 503}
	endpoint := httptest.NewServer(out)
	defer endpoint.Close()
	p := puller(t, endpoint.URL, relay)
	p.Round(context.Background())
	out.mu.Lock()
	out.status = 0
	out.mu.Unlock()
	p.Round(context.Background())
	if n := len(out.records()); n != 3 {
		t.Fatalf("after a failed export, %d of 3 forwarded", n)
	}
}

func TestRecordsMarkLostEvents(t *testing.T) {
	req := Records(Cell{Namespace: "apc-x", Pod: "proxy-0"}, cellrelay.HistoryPageBody{Lost: 7})
	if len(req.ResourceLogs) != 1 {
		t.Fatalf("resource logs = %d", len(req.ResourceLogs))
	}
	rec := req.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	if rec.EventName != "glovecell.tool_history_lost" || rec.Attributes[0].Value.GetIntValue() != 7 {
		t.Errorf("lost marker = %v", rec)
	}
}

func TestCellsComeFromCellProxySlicesOnly(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	ready, notReady := true, false
	slice := func(ns, service string, owner bool, ok *bool, addr string) *discoveryv1.EndpointSlice {
		labels := map[string]string{discoveryv1.LabelServiceName: service}
		if owner {
			labels[api.OwnerLabel] = "uid"
		}
		return &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: service + "-" + addr, Labels: labels}, AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints: []discoveryv1.Endpoint{{Addresses: []string{addr}, Conditions: discoveryv1.EndpointConditions{Ready: ok}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Name: "proxy-abc"}}}}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		slice("apc-a", "proxy", true, &ready, "10.0.0.1"),
		slice("apc-b", "proxy", true, &notReady, "10.0.0.2"),
		slice("apc-c", "proxy", false, &ready, "10.0.0.3"),  // not a cell's Service
		slice("default", "proxy", true, &ready, "10.0.0.4"), // not a cell namespace
		slice("apc-d", "worker", true, &ready, "10.0.0.5"),
	).Build()
	cells, err := FromEndpointSlices(c)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(cells) != 1 || cells[0] != (Cell{Namespace: "apc-a", Pod: "proxy-abc", Address: "10.0.0.1"}) {
		t.Fatalf("cells = %+v", cells)
	}
}

func TestParseHeaders(t *testing.T) {
	h, err := ParseHeaders("Authorization=Basic%20dXNlcjpwYXNz, X-Scope=a")
	if err != nil || h.Get("Authorization") != "Basic dXNlcjpwYXNz" || h.Get("X-Scope") != "a" {
		t.Fatalf("%v %v", h, err)
	}
	if _, err := ParseHeaders("novalue"); err == nil {
		t.Error("accepted a header without =")
	}
}
