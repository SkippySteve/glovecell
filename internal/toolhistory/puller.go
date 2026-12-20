// Package toolhistory is the cell tool history puller: one
// chart-installed pod that reads each cell relay's tool history (the inputs
// of the worker agents' tool calls, cellrelay/history.go), forwards it as
// OTLP log records to one configured endpoint, then acknowledges it so the
// relay drops it.
//
// The puller holds no credential for the cells: its only cluster access is
// reading EndpointSlices to find the cells' proxy pods, and the cells' network
// policy opens the history port to this pod only. Each record's cell is the
// namespace the puller found it in, never a value the worker sent.
package toolhistory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"
	discoveryv1 "k8s.io/api/discovery/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/cellrelay"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/network"
)

const (
	// MetricsAddress serves the puller's own counters.
	MetricsAddress = ":9464"
	// maxPages bounds the pages drained from one cell per round, so one busy
	// cell cannot starve the others.
	maxPages = 10
	scope    = "glovecell.cell-tool-history"
)

// Cell is one proxy pod to pull from.
type Cell struct {
	Namespace, Pod, Address string
}

// Puller drains every cell's tool history into Endpoint.
type Puller struct {
	// Endpoint is the OTLP/HTTP base URL; records go to Endpoint + /v1/logs.
	Endpoint string
	// Headers are sent with every export (OTEL_EXPORTER_OTLP_HEADERS form).
	Headers http.Header
	// Cells lists the cells to pull from.
	Cells func(context.Context) ([]Cell, error)
	// Port is the relay's history port (tests use another).
	Port     int
	Interval time.Duration
	HTTP     *http.Client

	Registry  *prometheus.Registry
	forwarded *prometheus.CounterVec
	lost      *prometheus.CounterVec
	failures  *prometheus.CounterVec
	cells     prometheus.Gauge
}

// New returns a puller with its counters registered.
func New(endpoint string, cells func(context.Context) ([]Cell, error)) *Puller {
	p := &Puller{Endpoint: strings.TrimRight(endpoint, "/"), Cells: cells, Port: network.TelemetryHistoryPort, Interval: 15 * time.Second,
		HTTP: &http.Client{Timeout: 10 * time.Second}, Headers: http.Header{}, Registry: prometheus.NewRegistry()}
	p.forwarded = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "glovecell_tool_history_forwarded_total", Help: "Tool events forwarded, by cell namespace."}, []string{"namespace"})
	p.lost = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "glovecell_tool_history_lost_total", Help: "Tool events a relay dropped before they were pulled (its list was full), by cell namespace."}, []string{"namespace"})
	p.failures = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "glovecell_tool_history_failures_total", Help: "Failed steps by stage (discover, pull, export, ack)."}, []string{"stage"})
	p.cells = prometheus.NewGauge(prometheus.GaugeOpts{Name: "glovecell_tool_history_cells", Help: "Cells found in the last round."})
	p.Registry.MustRegister(p.forwarded, p.lost, p.failures, p.cells)
	for _, s := range []string{"discover", "pull", "export", "ack"} {
		p.failures.WithLabelValues(s)
	}
	return p
}

// Round pulls once from every cell. Cells are drained in parallel, a few at a time.
func (p *Puller) Round(ctx context.Context) {
	cells, err := p.Cells(ctx)
	if err != nil {
		p.failures.WithLabelValues("discover").Inc()
		slog.Warn("tool history: listing cells failed", "error", err)
		return
	}
	p.cells.Set(float64(len(cells)))
	slots := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, c := range cells {
		wg.Add(1)
		slots <- struct{}{}
		go func(c Cell) {
			defer func() { <-slots; wg.Done() }()
			p.drain(ctx, c)
		}(c)
	}
	wg.Wait()
}

func (p *Puller) relayURL(c Cell, path string) string {
	return "http://" + net.JoinHostPort(c.Address, strconv.Itoa(p.Port)) + path
}

// drain forwards a cell's pages until it is empty, a step fails, or maxPages.
func (p *Puller) drain(ctx context.Context, c Cell) {
	for range maxPages {
		page, err := p.pull(ctx, c)
		if err != nil {
			p.failures.WithLabelValues("pull").Inc()
			slog.Debug("tool history: pull failed", "namespace", c.Namespace, "pod", c.Pod, "error", err)
			return
		}
		if len(page.Events) == 0 && page.Lost == 0 {
			return
		}
		if err := p.export(ctx, c, page); err != nil {
			p.failures.WithLabelValues("export").Inc()
			slog.Warn("tool history: export failed; the relay keeps the events", "namespace", c.Namespace, "error", err)
			return
		}
		through := uint64(0)
		if n := len(page.Events); n > 0 {
			through = page.Events[n-1].Seq
		}
		if err := p.ack(ctx, c, through); err != nil {
			p.failures.WithLabelValues("ack").Inc()
			slog.Warn("tool history: ack failed; the next round may send these events again", "namespace", c.Namespace, "error", err)
			return
		}
		p.forwarded.WithLabelValues(c.Namespace).Add(float64(len(page.Events)))
		if page.Lost > 0 {
			p.lost.WithLabelValues(c.Namespace).Add(float64(page.Lost))
		}
		if len(page.Events) < cellrelay.HistoryPage {
			return
		}
	}
}

func (p *Puller) pull(ctx context.Context, c Cell) (cellrelay.HistoryPageBody, error) {
	var page cellrelay.HistoryPageBody
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.relayURL(c, "/v1/tool-events"), nil)
	if err != nil {
		return page, err
	}
	res, err := p.HTTP.Do(req)
	if err != nil {
		return page, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return page, fmt.Errorf("relay answered %d", res.StatusCode)
	}
	// A page is bounded by the relay; the limit here guards against a
	// tampered relay sending without end.
	err = json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&page)
	return page, err
}

func (p *Puller) ack(ctx context.Context, c Cell, through uint64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.relayURL(c, "/v1/tool-events/ack?through="+strconv.FormatUint(through, 10)), nil)
	if err != nil {
		return err
	}
	res, err := p.HTTP.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return fmt.Errorf("relay answered %d", res.StatusCode)
	}
	return nil
}

func str(k, v string) *common.KeyValue {
	return &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: v}}}
}

// services names each agent kind the way the agents name themselves.
var services = map[string]string{"claude_code": "claude-code", "codex": "codex"}

// Records turns one cell's page into an OTLP logs request shaped like the
// agents' own events (event name "claude_code.tool_result", the same
// attribute keys), so a backend that reads the agents' native events reads
// these too. The resource says which cell, set from discovery.
func Records(c Cell, page cellrelay.HistoryPageBody) *collogs.ExportLogsServiceRequest {
	byComponent := map[string][]*logspb.LogRecord{}
	order := []string{}
	for _, e := range page.Events {
		name := e.Component + "." + e.Event
		attrs := []*common.KeyValue{str("event.name", e.Event)}
		for _, k := range sortedKeys(e.Attributes) {
			v := e.Attributes[k]
			if k == "duration_ms" {
				if n, err := strconv.ParseInt(v, 10, 64); err == nil {
					attrs = append(attrs, &common.KeyValue{Key: k, Value: &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: n}}})
					continue
				}
			}
			attrs = append(attrs, str(k, v))
		}
		if e.Truncated {
			attrs = append(attrs, &common.KeyValue{Key: "glovecell.truncated", Value: &common.AnyValue{Value: &common.AnyValue_BoolValue{BoolValue: true}}})
		}
		attrs = append(attrs, &common.KeyValue{Key: "glovecell.seq", Value: &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: int64(e.Seq)}}})
		if _, ok := byComponent[e.Component]; !ok {
			order = append(order, e.Component)
		}
		byComponent[e.Component] = append(byComponent[e.Component], &logspb.LogRecord{
			TimeUnixNano: e.TimeUnixNs, ObservedTimeUnixNano: uint64(time.Now().UnixNano()), EventName: name,
			Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: name}}, Attributes: attrs,
		})
	}
	if page.Lost > 0 {
		order = append(order, "glovecell")
		byComponent["glovecell"] = []*logspb.LogRecord{{
			ObservedTimeUnixNano: uint64(time.Now().UnixNano()), EventName: "glovecell.tool_history_lost",
			Body:       &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: "glovecell.tool_history_lost"}},
			Attributes: []*common.KeyValue{{Key: "lost", Value: &common.AnyValue{Value: &common.AnyValue_IntValue{IntValue: int64(page.Lost)}}}},
		}}
	}
	out := &collogs.ExportLogsServiceRequest{}
	for _, comp := range order {
		service := services[comp]
		if service == "" {
			service = "glovecell"
		}
		out.ResourceLogs = append(out.ResourceLogs, &logspb.ResourceLogs{
			Resource: &resourcepb.Resource{Attributes: []*common.KeyValue{
				str("service.name", service), str("k8s.namespace.name", c.Namespace), str("k8s.pod.name", c.Pod),
				str("glovecell.cell", c.Namespace), str("glovecell.source", "cell-tool-history"),
			}},
			ScopeLogs: []*logspb.ScopeLogs{{Scope: &common.InstrumentationScope{Name: scope}, LogRecords: byComponent[comp]}},
		})
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

func (p *Puller) export(ctx context.Context, c Cell, page cellrelay.HistoryPageBody) error {
	body, err := proto.Marshal(Records(c, page))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Endpoint+"/v1/logs", bytes.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range p.Headers {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	res, err := p.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("endpoint answered %d", res.StatusCode)
	}
	return nil
}

// FromEndpointSlices finds the cells' proxy pods: EndpointSlices of Services
// named proxy that carry the cell owner label, ready addresses only.
func FromEndpointSlices(c client.Reader) func(context.Context) ([]Cell, error) {
	return func(ctx context.Context) ([]Cell, error) {
		var slices discoveryv1.EndpointSliceList
		if err := c.List(ctx, &slices, client.MatchingLabels{discoveryv1.LabelServiceName: "proxy"}, client.HasLabels{api.OwnerLabel}); err != nil {
			return nil, err
		}
		out := []Cell{}
		for _, s := range slices.Items {
			if !strings.HasPrefix(s.Namespace, "apc-") {
				continue
			}
			for _, e := range s.Endpoints {
				if e.Conditions.Ready != nil && !*e.Conditions.Ready || len(e.Addresses) == 0 {
					continue
				}
				pod := ""
				if e.TargetRef != nil {
					pod = e.TargetRef.Name
				}
				out = append(out, Cell{Namespace: s.Namespace, Pod: pod, Address: e.Addresses[0]})
			}
		}
		return out, nil
	}
}

// ParseHeaders reads OTEL_EXPORTER_OTLP_HEADERS ("k1=v1,k2=v2", values URL-encoded).
func ParseHeaders(raw string) (http.Header, error) {
	h := http.Header{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, errors.New("invalid OTEL_EXPORTER_OTLP_HEADERS")
		}
		value, err := url.QueryUnescape(strings.TrimSpace(v))
		if err != nil {
			return nil, errors.New("invalid OTEL_EXPORTER_OTLP_HEADERS")
		}
		h.Set(strings.TrimSpace(k), value)
	}
	return h, nil
}

// Run pulls every Interval until ctx ends, serving /metrics and /healthz.
func Run(ctx context.Context, reader client.Reader) error {
	endpoint := os.Getenv("TOOL_HISTORY_ENDPOINT")
	if u, err := url.Parse(endpoint); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("TOOL_HISTORY_ENDPOINT must be an http(s) OTLP base URL")
	}
	p := New(endpoint, FromEndpointSlices(reader))
	headers, err := ParseHeaders(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"))
	if err != nil {
		return err
	}
	p.Headers = headers
	if v := os.Getenv("TOOL_HISTORY_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Second {
			return errors.New("TOOL_HISTORY_INTERVAL must be a duration of at least 1s")
		}
		p.Interval = d
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(p.Registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	srv := &http.Server{Addr: MetricsAddress, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	failed := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed <- err
		}
	}()
	slog.Info("cell tool history puller running", "interval", p.Interval.String())
	tick := time.NewTicker(p.Interval)
	defer tick.Stop()
	for {
		p.Round(ctx)
		select {
		case <-ctx.Done():
			c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			return srv.Shutdown(c)
		case err := <-failed:
			return err
		case <-tick.C:
		}
	}
}
