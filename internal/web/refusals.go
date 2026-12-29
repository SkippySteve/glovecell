package web

// Refusal collector for Ask mode (docs/proxy-approvals.md): about every 30
// seconds the controller asks each Ask-mode project proxy for the requests it
// refused that an approval could admit (the "refusals" op of
// `agent-project-controller download-grant`, run in the proxy container over
// the same exec path as downloads) and files each as a pending access
// request. The proxy keeps only names, methods, paths and digests, so no
// query, body or header value reaches the database. Nothing is approved
// here: a person decides in the console.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "git.cluster.aimingupward.com/steve/agent-project-controller/api/v1alpha1"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/notify"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/proxy"
	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/store"
)

// RefusalRequester is the RequestedBy of a request a proxy refused.
const RefusalRequester = "proxy"

// RefusalCollector files Ask-mode refusals as access requests.
type RefusalCollector struct {
	Server *Server
	// Exec runs a command in a container of a project pod.
	Exec func(ctx context.Context, namespace, pod, container string, command []string, stdin io.Reader, stdout, stderr io.Writer) error
	// Interval between pulls; zero means 30 seconds.
	Interval time.Duration
}

// Run pulls until ctx ends.
func (c *RefusalCollector) Run(ctx context.Context) {
	every := c.Interval
	if every == 0 {
		every = 30 * time.Second
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			c.collect(ctx)
		}
	}
}

// collect pulls once from every Ask-mode project that is running. While the
// database is down nothing is drained: the proxies keep their lists (bounded)
// and refused requests are recorded again when they recur.
func (c *RefusalCollector) collect(ctx context.Context) {
	s := c.Server
	if !s.askMode() || !s.Database.status().Ready {
		return
	}
	var list api.ProjectWorkspaceList
	if err := s.Client.List(ctx, &list, client.InNamespace(s.Namespace)); err != nil {
		slog.WarnContext(ctx, "refusal collector: projects unavailable", "error", err.Error())
		return
	}
	for i := range list.Items {
		obj := &list.Items[i]
		if obj.Spec.DesiredState != api.DesiredRunning || obj.Status.Phase != api.PhaseReady || !c.inAskMode(ctx, obj) {
			continue
		}
		if err := c.collectProject(ctx, obj.Name); err != nil {
			slog.WarnContext(ctx, "refusal collector: project skipped", "workspace", obj.Name, "error", err.Error())
		}
	}
}

func (c *RefusalCollector) inAskMode(ctx context.Context, obj *api.ProjectWorkspace) bool {
	if !projectNamespacePattern.MatchString(obj.Status.Namespace) {
		return false
	}
	cm := &corev1.ConfigMap{}
	if err := c.Server.Client.Get(ctx, types.NamespacedName{Namespace: obj.Status.Namespace, Name: "proxy-policy"}, cm); err != nil || cm.Labels[api.OwnerLabel] != string(obj.UID) {
		return false
	}
	var cfg proxy.Config
	return json.Unmarshal([]byte(cm.Data["policy.json"]), &cfg) == nil && cfg.Approvals
}

type errText string

func (e errText) Error() string { return string(e) }

func (c *RefusalCollector) collectProject(ctx context.Context, name string) error {
	s := c.Server
	t, _, msg := s.projectTarget(ctx, name, "proxy")
	if t == nil {
		return errText(msg)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, errOut := limitedBuffer{limit: 512 << 10}, limitedBuffer{}
	if err := c.Exec(ctx, t.ns, t.proxy, "proxy", grantCommand, strings.NewReader(`{"op":"refusals"}`+"\n"), &out, &errOut); err != nil {
		return errText("the proxy did not answer")
	}
	var answer struct {
		Refusals []proxy.Refusal `json:"refusals"`
	}
	if err := json.Unmarshal([]byte(out.String()), &answer); err != nil {
		return errText("the proxy's answer is unreadable")
	}
	for _, r := range answer.Refusals {
		target := store.Target{Scheme: "https", Host: r.Request.Host, Port: 443, Method: r.Request.Method, Path: r.Request.Path}
		switch {
		case r.Request.Method == proxy.RefusalConnect:
			target.Path = "/"
		case r.Exact():
			target.Fingerprint = store.ExactFingerprint(r.Request.Query, r.Request.Body, r.Request.Headers)
		default:
			// A body over 1 MiB: approving the request could not admit
			// it, only a broad rule can, so it is not filed.
			slog.InfoContext(ctx, "refused request needs a broad rule", "workspace", t.obj.Name, "host", target.Host, "method", target.Method, "count", r.Count)
			continue
		}
		req, created, err := s.Database.Store.CreateRequest(ctx, store.NewRequest{WorkspaceUID: t.uid, Workspace: t.obj.Name, Target: target, RequestedBy: RefusalRequester})
		if err != nil {
			slog.WarnContext(ctx, "refusal not recorded", "workspace", t.obj.Name, "host", target.Host, "error", err.Error())
			continue
		}
		if created {
			s.Notifier.Pending(ctx, notify.Web(t.obj.Name, req.ID, target.Method, target.Scheme, target.Host, target.Port))
		}
	}
	return nil
}
