package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"github.com/go-git/go-git/v5/plumbing/transport/file"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/google/go-github/v94/github"

	"github.com/sphr2k/ci/internal/build"
	"github.com/sphr2k/ci/internal/gittest"
	"github.com/sphr2k/ci/internal/rollout"
)

const address = "https://github.com/sphr2k/gitops.git"

const rootApp = `apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: root, namespace: argocd}
spec: {project: default, source: {path: rendered}}
`

func child(name string) string {
	return "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata: {name: " + name + ", namespace: argocd}\nspec: {project: default}\n"
}

// place has a real deployment repository and a real GitOps repository. Platformctl and Argo CD are simulated: the state is
// the file `state` of the checkout.
type place struct {
	t       *testing.T
	d       Deployment
	remote  string
	healthy bool
	tip     string
	log     strings.Builder
	// afterApply runs once the state is published.
	afterApply func()
}

func (p *place) git(directory string, args ...string) string {
	p.t.Helper()
	output, err := build.Exec(p.t.Output())(context.Background(), build.Command{Directory: directory, Name: "git", Args: args,
		Env: []string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com"}})
	if err != nil {
		p.t.Fatal(err)
	}
	return strings.TrimSpace(string(output))
}

func (p *place) write(directory string, files map[string]string) {
	p.t.Helper()
	for name, text := range files {
		path := filepath.Join(directory, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o600)); err != nil {
			p.t.Fatal(err)
		}
	}
}

// rendered is what platformctl makes of a checkout.
func (p *place) rendered(root, target string) error {
	state, err := os.ReadFile(filepath.Join(root, "state"))
	if err != nil {
		return err
	}
	p.write(target, map[string]string{"root-app.yaml": rootApp, "rendered/app.yaml": string(state)})
	return nil
}

func (p *place) run(ctx context.Context, c build.Command) ([]byte, error) {
	if c.Name != "mise" {
		return build.Exec(p.t.Output())(ctx, c)
	}
	line := strings.Join(c.Args, " ")
	fmt.Fprintln(&p.log, line)
	if line == "run check" {
		return nil, nil
	}
	clone := ""
	for _, variable := range c.Env {
		if value, found := strings.CutPrefix(variable, "GITOPS_REPO="); found {
			clone = value
		}
	}
	root := c.Args[slices.Index(c.Args, "--repo-root")+1]
	switch c.Args[3] {
	case "export":
		return nil, p.rendered(root, c.Args[slices.Index(c.Args, "--to")+1])
	case "plan":
		if changes := p.git(clone, "status", "--porcelain"); changes != "" {
			p.t.Errorf("the clone is not clean for the plan: %s", changes)
		}
		return nil, nil
	case "apply":
		if err := p.rendered(root, clone); err != nil {
			return nil, err
		}
		p.git(clone, "add", "--all")
		if p.git(clone, "status", "--porcelain") != "" {
			p.git(clone, "commit", "--quiet", "-m", "apply")
			p.git(clone, "push", "--quiet", p.remote, "HEAD:main")
		}
		if p.afterApply != nil {
			p.afterApply()
		}
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected %s", line)
}

// remote is GitHub. It serves the GitOps repository from a directory.
type remote struct {
	*place
	transport.Transport
}

func (r remote) endpoint(endpoint *transport.Endpoint, auth transport.AuthMethod) *transport.Endpoint {
	if login, ok := auth.(*githttp.BasicAuth); !ok || endpoint.String() != address || login.Username != "x-access-token" || login.Password != "token" {
		r.t.Errorf("%s with the login %v", endpoint, auth)
	}
	return &transport.Endpoint{Protocol: "file", Path: r.remote}
}

func (r remote) NewUploadPackSession(endpoint *transport.Endpoint, auth transport.AuthMethod) (transport.UploadPackSession, error) {
	return r.Transport.NewUploadPackSession(r.endpoint(endpoint, auth), nil)
}

func (r remote) NewReceivePackSession(endpoint *transport.Endpoint, auth transport.AuthMethod) (transport.ReceivePackSession, error) {
	return r.Transport.NewReceivePackSession(r.endpoint(endpoint, auth), nil)
}

// RoundTrip is Argo CD. It runs the newest published state.
func (p *place) RoundTrip(*http.Request) (*http.Response, error) {
	health := "Degraded"
	if p.healthy {
		health = "Healthy"
	}
	var items []any
	for _, name := range []string{"root", "app"} {
		items = append(items, map[string]any{"metadata": map[string]string{"name": name, "namespace": "argocd"}, "spec": map[string]string{"project": "default"},
			"status": map[string]any{"sync": map[string]string{"status": "Synced", "revision": p.git(p.remote, "rev-parse", "main")}, "health": map[string]string{"status": health}}})
	}
	text, err := json.Marshal(map[string]any{"items": items})
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(text)))}, err
}

func start(t *testing.T, before, after string) *place {
	t.Helper()
	p := &place{t: t, remote: filepath.Join(t.TempDir(), "gitops.git"), healthy: true}
	repo := gittest.New(t)
	platform := "cluster:\n  gitops:\n    repository: " + address + "\n    revision: main\n"
	repo.Commit("feat: a", gittest.Files("platform.yaml", platform, "state", before))
	head := repo.Commit("feat: b", gittest.Files("state", after))
	p.git(repo.Directory, "checkout", "--quiet", "--force", head)
	seed := t.TempDir()
	p.git(seed, "init", "--quiet", "--initial-branch=main")
	if err := p.rendered(repo.Directory, seed); err != nil {
		t.Fatal(err)
	}
	p.write(seed, map[string]string{"rendered/app.yaml": before})
	p.git(seed, "add", "--all")
	p.git(seed, "commit", "--quiet", "-m", "published")
	p.git(seed, "clone", "--quiet", "--bare", ".", p.remote)
	client.InstallProtocol("https", remote{p, file.DefaultClient})
	t.Cleanup(func() { client.InstallProtocol("https", githttp.DefaultClient) })
	p.tip = head
	p.d = Deployment{Root: repo.Directory, Commit: head, Run: p.run, Mask: func(string) {},
		Lease:   func(_ context.Context, work func(string) error) error { return work("token") },
		Tip:     func(context.Context) (string, error) { return p.tip, nil },
		Healthy: func(context.Context) error { return nil },
		Monitor: rollout.Monitor{URL: "https://argocd.example.com", Identity: func(context.Context, string) (string, error) { return "", nil },
			Transport: p, Log: t.Output(), Timeout: 20 * time.Millisecond, Interval: time.Millisecond}}
	return p
}

func (p *place) published() string { return p.git(p.remote, "show", "main:rendered/app.yaml") }
func (p *place) commits() string   { return p.git(p.remote, "rev-list", "--count", "main") }

func TestApply(t *testing.T) {
	p := start(t, child("old"), child("app"))
	if err := p.d.Apply(t.Context()); err != nil || !strings.Contains(p.published(), "name: app") || p.commits() != "2" {
		t.Errorf("%v, published %s", err, p.published())
	}
}

func TestAnUnhealthyRolloutGoesBack(t *testing.T) {
	p := start(t, child("old"), child("app"))
	p.healthy = false
	err := p.d.Apply(t.Context())
	if !errors.Is(err, rollout.ErrUnhealthy) || !strings.Contains(err.Error(), "is published again as") {
		t.Error(err)
	}
	if !strings.Contains(p.published(), "name: old") || p.commits() != "3" {
		t.Errorf("published %s", p.published())
	}
	if log := p.git(p.remote, "log", "-1", "--format=%an %ae %cn %s", "main"); !strings.HasPrefix(log, "github-actions[bot] 41898282+github-actions[bot]@users.noreply.github.com github-actions[bot] rollback: ") {
		t.Errorf("published by %s", log)
	}

	// Without a change there is nothing to go back to.
	p = start(t, child("app"), child("app"))
	p.healthy = false
	if err := p.d.Apply(t.Context()); err == nil || !strings.Contains(err.Error(), "nothing to go back to") || p.commits() != "1" {
		t.Error(err)
	}

}

// Somebody else can publish from a branch meanwhile. Argo CD then never runs the state of this rollout.
func TestAnOvertakenRolloutEnds(t *testing.T) {
	p := start(t, child("old"), child("app"))
	p.healthy = false
	p.d.Monitor.Timeout = time.Minute
	p.afterApply = func() {
		clone := filepath.Join(t.TempDir(), "x")
		p.git(p.remote, "clone", "--quiet", p.remote, clone)
		p.write(clone, map[string]string{"rendered/app.yaml": child("newer")})
		p.git(clone, "commit", "--quiet", "--all", "-m", "newer")
		p.git(clone, "push", "--quiet", "origin", "HEAD:main")
	}
	if err := p.d.Apply(t.Context()); err != nil || !strings.Contains(p.published(), "newer") {
		t.Errorf("%v, published %s", err, p.published())
	}
}

func TestACancelledRolloutGoesBack(t *testing.T) {
	p := start(t, child("old"), child("app"))
	p.healthy = false
	ctx, cancel := context.WithCancel(t.Context())
	p.afterApply = cancel
	p.d.Monitor.Timeout = time.Minute
	if err := p.d.Apply(ctx); err == nil || !strings.Contains(p.published(), "name: old") {
		t.Errorf("%v, published %s", err, p.published())
	}
}

func TestAFailedApply(t *testing.T) {
	for name, publishes := range map[string]bool{"after the push": true, "before the push": false} {
		p := start(t, child("old"), child("app"))
		run := p.d.Run
		p.d.Run = func(ctx context.Context, c build.Command) ([]byte, error) {
			if c.Name == "mise" && c.Args[3] == "apply" {
				if !publishes {
					clone := strings.TrimPrefix(c.Env[len(c.Env)-1], "GITOPS_REPO=")
					p.write(clone, map[string]string{"rendered/app.yaml": child("app")})
					p.git(clone, "commit", "--quiet", "--all", "-m", "not pushed")
				} else if _, err := run(ctx, c); err != nil {
					return nil, err
				}
				return nil, errors.New("platformctl failed")
			}
			return run(ctx, c)
		}
		err := p.d.Apply(t.Context())
		if err == nil || !strings.Contains(err.Error(), "platformctl failed") || strings.Contains(err.Error(), "Nothing was published") == publishes || !strings.Contains(p.published(), "name: old") {
			t.Errorf("%s: %v, published %s", name, err, p.published())
		}
	}
}

func TestAStaleRunPublishesNothing(t *testing.T) {
	p := start(t, child("old"), child("app"))
	p.tip = "0000000000000000000000000000000000000000"
	if err := p.d.Apply(t.Context()); err == nil || !strings.Contains(err.Error(), "Nothing was published") || p.commits() != "1" {
		t.Error(err)
	}
}

func TestPlan(t *testing.T) {
	const unreadable = "apiVersion: argoproj.io/v1alpha1\nkind: ApplicationSet\nmetadata: {name: x}\nspec: {generators: [{git: {}}]}\n"
	for name, test := range map[string]struct {
		change func(p *place)
		update bool
		after  string
		want   string
	}{
		"update":                 {func(*place) {}, true, child("app"), ""},
		"update after a failure": {func(p *place) { p.d.Healthy = func(context.Context) error { return errors.New("the last one failed") } }, true, child("app"), "the last one failed"},
		"person after a failure": {func(p *place) { p.d.Healthy = func(context.Context) error { return errors.New("the last one failed") } }, false, child("app"), ""},
		"unreadable state":       {func(*place) {}, false, unreadable, "ApplicationSet"},
		"unsupported repository": {func(p *place) {
			p.write(p.d.Root, map[string]string{"platform.yaml": "cluster: {gitops: {repository: https://example.com/a.git, revision: main}}"})
		}, false, child("app"), "GitOps repository"},
		"option instead of a branch": {func(p *place) {
			p.write(p.d.Root, map[string]string{"platform.yaml": "cluster: {gitops: {repository: " + address + ", revision: --upload-pack=x}}"})
		}, false, child("app"), "GitOps repository"},
	} {
		p := start(t, child("old"), test.after)
		test.change(p)
		err := p.d.Plan(t.Context(), test.update)
		if (err == nil) != (test.want == "") || err != nil && !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		}
		if planned := strings.Contains(p.log.String(), "platformctl plan apps") && strings.Contains(p.log.String(), "run check"); planned != (test.want == "") {
			t.Errorf("%s: ran %s", name, p.log.String())
		}
		if p.commits() != "1" {
			t.Errorf("%s: published", name)
		}
	}
	// Somebody has published from a branch, so main is not what runs.
	p := start(t, child("old"), child("app"))
	clone := filepath.Join(t.TempDir(), "x")
	p.git(p.remote, "clone", "--quiet", p.remote, clone)
	p.write(clone, map[string]string{"rendered/app.yaml": child("branch"), "rendered/c.yaml": "", "rendered/a.yaml": "", "rendered/d.yaml": "", "rendered/b.yaml": ""})
	p.git(clone, "add", "--all")
	p.git(clone, "commit", "--quiet", "-m", "branch")
	p.git(clone, "push", "--quiet", "origin", "HEAD:main")
	const changes = "D rendered/a.yaml\n D rendered/b.yaml\n D rendered/c.yaml\n D rendered/d.yaml\n M rendered/app.yaml"
	if err := p.d.Plan(t.Context(), true); err == nil || !strings.HasSuffix(err.Error(), changes) {
		t.Error(err)
	}
	if err := p.d.Plan(t.Context(), false); err != nil {
		t.Error(err)
	}
}

// The state replaces files of the clone, as `cp -R` did.
func TestOverlay(t *testing.T) {
	directory, state := t.TempDir(), t.TempDir()
	p := &place{t: t}
	p.write(directory, map[string]string{"README.md": "kept", "root-app.yaml": "a longer old text", "rendered/kept.yaml": "kept", "link": "a file"})
	p.write(state, map[string]string{"root-app.yaml": "new", "rendered/app/new.yaml": "new", "run": "new"})
	if err := errors.Join(os.Chmod(filepath.Join(state, "run"), 0o700), os.Symlink("run", filepath.Join(state, "link")), overlay(directory, os.DirFS(state))); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"README.md": "kept", "root-app.yaml": "new", "rendered/kept.yaml": "kept", "rendered/app/new.yaml": "new", "link": "new"} {
		if text, err := os.ReadFile(filepath.Join(directory, name)); err != nil || string(text) != want {
			t.Errorf("%s: got %q, %v", name, text, err)
		}
	}
	if target, err := os.Readlink(filepath.Join(directory, "link")); err != nil || target != "run" {
		t.Errorf("the link names %q, %v", target, err)
	}
	for name, executable := range map[string]bool{"run": true, "root-app.yaml": false} {
		if info, err := os.Stat(filepath.Join(directory, name)); err != nil || (info.Mode()&0o100 != 0) != executable {
			t.Errorf("%s: %v, %v", name, info, err)
		}
	}
}

func TestLastRollout(t *testing.T) {
	const steps = `,"steps":[{"name":"apply"}]`
	job := func(name, status, conclusion, more string) string {
		return `{"name":"` + name + `","status":"` + status + `","conclusion":"` + conclusion + `"` + more + `}`
	}
	healthy, failed := job("ci / gitops", "completed", "success", steps), job("ci / gitops", "completed", "failure", steps)
	for name, test := range map[string]struct {
		runs    []string // newest first
		healthy bool
	}{
		"healthy":                      {[]string{healthy, failed}, true},
		"dispatch failed":              {[]string{healthy + "," + job("ci / announce / start", "completed", "failure", steps)}, true},
		"failed, dispatch worked":      {[]string{failed + "," + job("ci / announce / start", "completed", "success", steps)}, false},
		"failed before":                {[]string{failed, healthy}, false},
		"cancelled while running":      {[]string{job("ci / gitops", "completed", "cancelled", steps), healthy}, false},
		"timed out":                    {[]string{job("ci / gitops", "completed", "timed_out", steps), healthy}, false},
		"running":                      {[]string{job("ci / gitops", "in_progress", "", steps), healthy}, true},
		"running after a failure":      {[]string{job("ci / gitops", "in_progress", "", steps), failed}, false},
		"replaced while waiting":       {[]string{job("ci / gitops", "completed", "cancelled", ""), healthy}, true},
		"replaced after a failure":     {[]string{job("ci / gitops", "completed", "cancelled", ""), failed}, false},
		"selection failed":             {[]string{job("ci / select", "completed", "failure", steps), healthy}, true},
		"never finished":               {[]string{job("ci / gitops", "queued", "", "")}, false},
		"another job with a like name": {[]string{job("ci / not-gitops", "completed", "success", steps)}, false},
		"first rollout":                {nil, true},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/repos/sphr2k/homelab/actions/workflows/ci.yml/runs" && r.URL.Query().Get("branch") == "main" && r.URL.Query().Get("event") == "push" {
				var runs []string
				for n := range test.runs {
					runs = append(runs, fmt.Sprintf(`{"id":%d,"head_sha":"abc"}`, n+1))
				}
				_, _ = fmt.Fprintf(w, `{"workflow_runs":[%s]}`, strings.Join(runs, ","))
				return
			}
			var id int
			if _, err := fmt.Sscanf(r.URL.Path, "/repos/sphr2k/homelab/actions/runs/%d/jobs", &id); err != nil || id > len(test.runs) {
				t.Errorf("%s: asked %s", name, r.URL)
				return
			}
			_, _ = fmt.Fprintf(w, `{"jobs":[%s]}`, test.runs[id-1])
		}))
		api, err := github.NewClient(github.WithURLs(&server.URL, nil))
		if err != nil {
			t.Fatal(err)
		}
		if err := LastRollout(t.Context(), api, "sphr2k/homelab", "ci.yml"); (err == nil) != test.healthy {
			t.Errorf("%s: %v", name, err)
		}
		server.Close()
		if err := LastRollout(t.Context(), api, "sphr2k/homelab", "ci.yml"); err == nil {
			t.Errorf("%s: healthy without GitHub", name)
		}
	}
}
