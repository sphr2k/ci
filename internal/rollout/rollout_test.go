package rollout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

const revision = "1111111111111111111111111111111111111111"

const root = `---
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: example-root, namespace: argocd}
spec: {project: default, source: {path: rendered/argocd-apps}}
`

const sets = `---
{apiVersion: "argoproj.io/v1alpha1", kind: "ApplicationSet", metadata: {name: "apps", namespace: "argocd"}, spec: {
  generators: [{list: {elements: [{name: "web", path: "rendered/apps/web", wave: "10"}]}}],
  template: {metadata: {name: "{{ .name }}", namespace: "argocd"}, spec: {project: "apps"}}}}
---
{apiVersion: "argoproj.io/v1alpha1", kind: "ApplicationSet", metadata: {name: "platform", namespace: "argocd"}, spec: {
  generators: [{list: {elements: [{name: "dns"}]}}],
  template: {metadata: {name: "{{.name}}"}, spec: {project: "platform"}}}}
---
{apiVersion: "argoproj.io/v1alpha1", kind: "AppProject", metadata: {name: "apps", namespace: "argocd"}, spec: {sourceRepos: ["https://example.test"]}}
---
{apiVersion: "example.test/v1", kind: "ApplicationNote", metadata: {name: "other"}}
`

func published(root, sets string) fstest.MapFS {
	return fstest.MapFS{"root-app.yaml": {Data: []byte(root)}, "rendered/argocd-apps/sets.yaml": {Data: []byte(sets)},
		"rendered/argocd-apps/README.md": {Data: []byte("{")}, "rendered/apps/web/deployment.yaml": {Data: []byte("kind: Deployment")}}
}

var fixture = []Application{{"argocd", "example-root", "default"}, {"argocd", "web", "apps"}, {"argocd", "dns", "platform"}}

func TestExpected(t *testing.T) {
	got, err := Expected(published(root, sets))
	if err != nil || !slices.Equal(got, fixture) {
		t.Errorf("got %v, %v", got, err)
	}
	// A child that the new revision drops is no longer expected.
	got, err = Expected(published(root, strings.Replace(sets, `[{name: "dns"}]`, `[]`, 1)))
	if err != nil || !slices.Equal(got, fixture[:2]) {
		t.Errorf("got %v, %v", got, err)
	}
}

func TestExpectedRefusesWhatItCannotCount(t *testing.T) {
	replace := func(old, new string) string { return strings.Replace(sets, old, new, 1) }
	for name, test := range map[string]struct{ root, sets, want string }{
		"no root":            {"---\nkind: ConfigMap", sets, "expected one Application"},
		"root outside":       {strings.Replace(root, "rendered/argocd-apps", "../other", 1), sets, "source path"},
		"missing directory":  {strings.Replace(root, "rendered/argocd-apps", "rendered/other", 1), sets, "not exist"},
		"no children":        {root, "", "no Application besides the root"},
		"another generator":  {root, replace(`{list: {elements: [{name: "dns"}]}}`, `{git: {}}`), "only list generators"},
		"combined generator": {root, replace(`{list: {elements: [{name: "dns"}]}}`, `{list: {elements: [{name: "dns"}]}, git: {}}`), "only list generators"},
		"computed name":      {root, replace(`"{{.name}}"`, `"x-{{.name}}"`), "unsupported name template"},
		"computed project":   {root, replace(`"platform"}}}}`, `"{{.project}}"}}}}`), "unsupported project"},
		"nameless element":   {root, replace(`{name: "dns"}`, `{path: "dns"}`), "has no name"},
		"repeated name":      {root, replace(`{name: "dns"}`, `{name: "web"}`), "repeated Application argocd/web"},
		"invalid YAML":       {root, "a: [", "sets.yaml"},
	} {
		if got, err := Expected(published(test.root, test.sets)); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v, %v, want %q", name, got, err, test.want)
		}
	}
}

type change func(*Observed)

func observe(applications []Application, changes ...change) []Observed {
	var result []Observed
	for i, application := range applications {
		var item Observed
		item.Metadata.Namespace, item.Metadata.Name, item.Spec.Project = application.Namespace, application.Name, application.Project
		item.Status.Sync.Status, item.Status.Sync.Revision, item.Status.Health.Status = "Synced", revision, "Healthy"
		if i < len(changes) && changes[i] != nil {
			changes[i](&item)
		}
		result = append(result, item)
	}
	return result
}

func TestPending(t *testing.T) {
	unhealthy := func(o *Observed) { o.Status.Health.Status = "Degraded" }
	stranger := Application{"argocd", "stranger", "apps"}
	for name, test := range map[string]struct {
		observed []Observed
		want     []string
	}{
		"complete":       {observe(fixture), nil},
		"root alone":     {observe(fixture[:1]), []string{"argocd/web: missing in project apps", "argocd/dns: missing in project platform"}},
		"missing root":   {observe(fixture[1:]), []string{"argocd/example-root: missing in project default"}},
		"missing child":  {observe(fixture[:2]), []string{"argocd/dns: missing in project platform"}},
		"nothing at all": {nil, []string{"argocd/example-root: missing in project default", "argocd/web: missing in project apps", "argocd/dns: missing in project platform"}},
		"unhealthy root": {observe(fixture, unhealthy), []string{"argocd/example-root: Synced, Degraded, 11111111"}},
		"old revision": {observe(fixture, nil, func(o *Observed) { o.Status.Sync.Revision = strings.Repeat("0", 40) }),
			[]string{"argocd/web: Synced, Healthy, 00000000"}},
		"not synced":   {observe(fixture, nil, nil, func(o *Observed) { o.Status.Sync.Status = "OutOfSync" }), []string{"argocd/dns: OutOfSync, Healthy, 11111111"}},
		"no status":    {observe(fixture, nil, func(o *Observed) { o.Status.Sync.Status, o.Status.Sync.Revision, o.Status.Health.Status = "", "", "" }), []string{"argocd/web: unknown, unknown, unknown"}},
		"a substitute": {observe([]Application{fixture[0], fixture[1], stranger}), []string{"argocd/dns: missing in project platform"}},
		"same name in another project": {observe([]Application{fixture[0], fixture[1], {"argocd", "dns", "apps"}}),
			[]string{"argocd/dns: missing in project platform"}},
		"a removed one is still deleted": {observe(append(slices.Clone(fixture), stranger), nil, nil, nil, func(o *Observed) { o.Status.Sync.Revision = strings.Repeat("0", 40) }),
			[]string{"argocd/stranger: Synced, Healthy, 00000000"}},
	} {
		if got := Pending(fixture, test.observed, revision); !slices.Equal(got, test.want) {
			t.Errorf("%s: got %q", name, got)
		}
	}
	if len(Pending(nil, nil, revision)) == 0 || len(Pending(fixture, observe(fixture, func(o *Observed) { o.Status.Sync.Revision = "" }), "")) == 0 {
		t.Error("an empty inventory or revision passes")
	}
}

type answers struct {
	t     *testing.T
	queue []func() (*http.Response, error)
	asked int
}

func (a *answers) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") != "Bearer jwt:argocd-status" {
		a.t.Errorf("unexpected authorization")
	}
	answer := a.queue[min(a.asked, len(a.queue)-1)]
	a.asked++
	return answer()
}

func items(status int, observed []Observed) func() (*http.Response, error) {
	return func() (*http.Response, error) {
		body, err := json.Marshal(map[string]any{"items": observed})
		return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://elsewhere.test/"}}, Body: io.NopCloser(bytes.NewReader(body))}, err
	}
}

// unchanged says that nobody has published a newer state.
func unchanged(context.Context) (string, error) { return revision, nil }

func wait(t *testing.T, queue ...func() (*http.Response, error)) (time.Duration, string, error) {
	t.Helper()
	start := time.Unix(0, 0).UTC()
	now := start
	var log bytes.Buffer
	monitor := Monitor{URL: "https://argocd.private.test/api/v1/applications", Transport: &answers{t: t, queue: queue}, Log: &log,
		Identity: func(_ context.Context, audience string) (string, error) { return "jwt:" + audience, nil },
		now:      func() time.Time { return now },
		sleep:    func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }}
	err := monitor.Wait(t.Context(), fixture, revision, unchanged)
	return now.Sub(start), log.String(), err
}

func TestWait(t *testing.T) {
	broken := func() (*http.Response, error) { return nil, errors.New("dial tcp 192.0.2.1: argocd.private.test") }
	// The new child appears on a later poll, while the gateway restarts in between.
	took, log, err := wait(t, items(200, observe(fixture[:2])), items(200, observe(fixture[:2])), broken, items(302, nil), items(200, observe(fixture)))
	if err != nil || took != time.Minute {
		t.Errorf("%v after %v", err, took)
	}
	want := "00:00:00 argocd/dns: missing in project platform\n00:00:30 unreachable: no connection\n00:00:45 unreachable: HTTP 302\n00:01:00 all 3 applications are healthy\n"
	if log != want {
		t.Errorf("got log\n%s", log)
	}
	took, log, err = wait(t, items(200, observe(fixture[:1])))
	if !errors.Is(err, ErrUnhealthy) || !strings.Contains(err.Error(), "argocd/web: missing") || took < 25*time.Minute || took > 26*time.Minute {
		t.Errorf("%v after %v", err, took)
	}
	if strings.Count(log, "\n") != 2 {
		t.Errorf("an unchanged state is repeated:\n%s", log)
	}
	if _, _, err := wait(t, broken); !errors.Is(err, ErrUnhealthy) || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "192.0.2.1") {
		t.Errorf("an unreachable Argo CD: %v", err)
	}
}

func TestWaitStopsWithTheJob(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	monitor := Monitor{URL: "https://argocd.private.test/", Transport: &answers{t: t, queue: []func() (*http.Response, error){func() (*http.Response, error) {
		cancel()
		return items(200, nil)()
	}}}, Log: io.Discard, Identity: func(_ context.Context, audience string) (string, error) { return "jwt:" + audience, nil }}
	if err := monitor.Wait(ctx, fixture, revision, unchanged); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}
