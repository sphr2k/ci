package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/forge"
	"github.com/sphr2k/ci/internal/forge/forgetest"
	"github.com/sphr2k/ci/internal/gittest"
	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
)

func save(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "input.json")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func cictl(getenv map[string]string, args ...string) (stdout, stderr string, err error) {
	var out, explanation bytes.Buffer
	err = run(context.Background(), args, func(name string) string { return getenv[name] }, &out, &explanation)
	return out.String(), explanation.String(), err
}

func TestPlanIsTheSameLocallyAndInAJob(t *testing.T) {
	repo := gittest.New(t)
	head := repo.Commit("feat: start", gittest.Files("product.toml", "[[go]]\ncli = \"./cmd/app\"\n"))
	event := plan.Event{Name: "push", Repository: "sphr2k/app", Ref: "refs/heads/main", SHA: head, Protected: true}
	inventory := save(t, plan.Inventory{Main: plan.Branch{SHA: head, Protected: true}})
	local, explanation, err := cictl(nil, "plan", "--repo", repo.Directory, "--event-file", save(t, event), "--inventory", inventory)
	if err != nil {
		t.Fatal(err)
	}
	outputs := save(t, "")
	if err := os.WriteFile(outputs, []byte("earlier=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	job, _, err := cictl(map[string]string{"GITHUB_EVENT_NAME": "push", "GITHUB_REPOSITORY": "sphr2k/app", "GITHUB_REF": "refs/heads/main",
		"GITHUB_SHA": head, "GITHUB_REF_PROTECTED": "true",
		"GITHUB_EVENT_PATH": save(t, map[string]any{"repository": map[string]bool{"private": false}}),
		"GITHUB_OUTPUT":     outputs},
		"plan", "--repo", repo.Directory, "--inventory", inventory, "--outputs")
	if err != nil {
		t.Fatal(err)
	}
	if local != job {
		t.Errorf("local plan\n%s\nplan in a job\n%s", local, job)
	}
	var result plan.Plan
	if err := json.Unmarshal([]byte(local), &result); err != nil {
		t.Fatal(err)
	}
	if written, err := os.ReadFile(outputs); err != nil || !strings.HasPrefix(string(written), "earlier=1\ngo=[{") {
		t.Errorf("got %s, %v", written, err)
	}
	if _, _, err := cictl(nil, "plan", "--repo", repo.Directory, "--event-file", save(t, event), "--inventory", inventory, "--outputs"); err == nil {
		t.Error("there is no place for the outputs")
	}
	if release := result.Products[0].Release; release.Tag != "v0.1.0" || !strings.Contains(explanation, "release  build v0.1.0, first release") {
		t.Errorf("got %+v and\n%s", release, explanation)
	}
}

func TestAFailedProductFailsThePlanAfterItIsWritten(t *testing.T) {
	repo := gittest.New(t)
	head := repo.Commit("feat: start", gittest.Files("product.toml", "[[go]]\ncli = \"./cmd/app\"\n"))
	event := plan.Event{Name: "push", Repository: "sphr2k/app", Ref: "refs/heads/main", SHA: head, Protected: true}
	inventory := plan.Inventory{Main: plan.Branch{SHA: head, Protected: true}, Tags: map[string]string{"v0.1.0": head}}
	out, _, err := cictl(nil, "plan", "--repo", repo.Directory, "--event-file", save(t, event), "--inventory", save(t, inventory))
	if err == nil || !json.Valid([]byte(out)) {
		t.Errorf("got %v and %q", err, out)
	}
}

func TestForgeLimitsCredentialsToTheCommand(t *testing.T) {
	for script, want := range map[string]int{`test "$GH_TOKEN" = secret-token`: 0, `false | true; exit 7`: 1, `exit 7`: 7} {
		server := &forgetest.Server{Grants: `[{"type":"github","request":{}}]`}
		environment := forgetest.Environment()
		environment["FORGE_RUN"] = script
		getenv := func(name string) string { return environment[name] }
		var out, stderr bytes.Buffer
		client := forge.FromActions(getenv, &out)
		client.Transport = server
		err := runForge(t.Context(), client, getenv, &out, &stderr)
		code := 0
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			code = exit.ExitCode()
		} else if err != nil {
			t.Error(err)
		}
		if code != want || len(server.Requests("https://api.github.com/installation/token")) != 1 {
			t.Errorf("%s: exit %d, want %d", script, code, want)
		}
	}
}

func TestForgeExportsToLaterSteps(t *testing.T) {
	server := &forgetest.Server{Grants: `[{"type":"github","request":{}}]`}
	environment := forgetest.Environment()
	environment["GITHUB_ENV"] = filepath.Join(t.TempDir(), "env")
	getenv := func(name string) string { return environment[name] }
	client := forge.FromActions(getenv, io.Discard)
	client.Transport = server
	if err := runForge(t.Context(), client, getenv, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(environment["GITHUB_ENV"])
	if err != nil || !strings.HasPrefix(string(data), "GH_TOKEN<<") || len(server.Requests("https://api.github.com/")) != 0 {
		t.Errorf("got %q, %v", data, err)
	}
}

func TestTitle(t *testing.T) {
	if _, _, err := cictl(map[string]string{"PR_TITLE": "fix: a"}, "title"); err != nil {
		t.Error(err)
	}
	if _, _, err := cictl(map[string]string{"PR_TITLE": "a"}, "title"); err == nil {
		t.Error("accepted a title without a type")
	}
}

func TestReleaseNeedsAJob(t *testing.T) {
	file := save(t, plan.Plan{Repository: "sphr2k/app"})
	for name, args := range map[string][]string{"no plan": {"release"}, "no such artifacts": {"release", "--plan", file, "--artifacts", "missing.json"}, "outside of a job": {"release", "--plan", file}} {
		out, _, err := cictl(nil, args...)
		if err == nil || out != "" {
			t.Errorf("%s: %v, printed %q", name, err, out)
		}
		if name == "outside of a job" && !strings.Contains(err.Error(), "id-token: write") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAJobGetsItsPlanFromTheEnvironment(t *testing.T) {
	for text, want := range map[string]string{"": "PLAN: EOF", `{"products":[]}`: "no image for Workers", `{"other":1}`: "unknown field"} {
		if _, _, err := cictl(map[string]string{"PLAN": text}, "container", "load"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", text, err, want)
		}
	}
}

func TestAttestNeedsArtifactsAndAJob(t *testing.T) {
	for text, want := range map[string]string{"{}": "nothing to attest", `{"cli":"ghcr.io/a@sha256:1"}`: "id-token: write"} {
		if _, _, err := cictl(nil, "attest", "--artifacts", saveText(t, text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
}

func saveText(t *testing.T, text string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "input.json")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestImagesNeedsACommand(t *testing.T) {
	for _, args := range [][]string{{"images"}, {"images", "publish"}} {
		if out, _, err := cictl(nil, args...); err == nil || out != "" {
			t.Errorf("%q: %v, printed %q", args, err, out)
		}
	}
}

func TestContainerNeedsACommandAndAnImage(t *testing.T) {
	none := save(t, plan.Plan{Repository: "sphr2k/app"})
	image := save(t, plan.Plan{Repository: "sphr2k/app", Products: []plan.Product{{Kind: product.Workers, Build: []product.Target{{Name: "helper", Kind: "image"}}}}})
	for _, args := range [][]string{{"container"}, {"container", "load"}, {"container", "load", "--plan", none}, {"container", "publish", "--plan", image}} {
		if out, _, err := cictl(nil, args...); err == nil || out != "" {
			t.Errorf("%q: %v, printed %q", args, err, out)
		}
	}
}

func TestProvenanceNeedsAFileAndAJob(t *testing.T) {
	file := save(t, "content")
	for _, args := range [][]string{{"provenance"}, {"provenance", file + ".missing"}, {"provenance", file}} {
		if out, _, err := cictl(nil, args...); err == nil || out != "" {
			t.Errorf("%q: %v, printed %q", args, err, out)
		}
	}
}

func TestArtifactNeedsAKnownKind(t *testing.T) {
	for _, args := range [][]string{{"build"}, {"build", "worker"}, {"publish", "image"}, {"smoke", "cli", "--name", "app", "--directory", "missing"}} {
		if out, _, err := cictl(nil, args...); err == nil || out != "" {
			t.Errorf("%q: %v, printed %q", args, err, out)
		}
	}
}

func TestAnnounce(t *testing.T) {
	const dispatched = "https://api.github.com/repos/sphr2k/ci/actions/workflows/updates.yml/dispatches"
	for name, test := range map[string]struct {
		status int
		works  bool
	}{"started": {204, true}, "refused": {403, false}, "down": {502, false}} {
		server := &forgetest.Server{Grants: `[{"type":"github","request":{}}]`, Answer: func(r forgetest.Request) *http.Response {
			if r.URL == dispatched {
				return forgetest.Response(test.status, "")
			}
			return nil
		}}
		env := forgetest.Environment()
		client := forge.FromActions(func(name string) string { return env[name] }, io.Discard)
		client.Transport = server
		if err := announce(t.Context(), client, server); (err == nil) != test.works {
			t.Errorf("%s: %v", name, err)
		}
		sent := server.Requests(dispatched)
		if len(sent) != 1 || sent[0].Method != "POST" || sent[0].Body != `{"ref":"main"}` || sent[0].Bearer == "" {
			t.Errorf("%s: sent %+v", name, sent)
		}
		if revoked := server.Requests("https://api.github.com/installation/token"); len(revoked) != 1 {
			t.Errorf("%s: the token was not revoked", name)
		}
	}
	if _, _, err := cictl(nil, "gitops", "delete"); err == nil {
		t.Error("accepted an unknown command")
	}
}

func TestUpdates(t *testing.T) {
	const repositories = "https://api.github.com/installation/repositories"
	bin := t.TempDir()
	// It stands for docker and shows how Renovate was started.
	script := "#!/bin/sh\necho \"$RENOVATE_REPOSITORIES with $RENOVATE_TOKEN:\" \"$@\" \"$RENOVATE_HOST_RULES\"\nexit ${RESULT:-0}\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	start := func(list string, args ...string) (string, error) {
		server := &forgetest.Server{Grants: `[{"type":"github","request":{}},{"type":"doppler","request":{"project":"cloud","config":"prd_ci_updates"}}]`,
			Secrets: map[string]string{"DOCKER_HUB_USERNAME": "jan", "DOCKER_HUB_TOKEN": "hub-token"}, Answer: func(r forgetest.Request) *http.Response {
				switch {
				case !strings.HasPrefix(r.URL, repositories):
					return nil
				case r.Bearer != "secret-token":
					t.Error("asked without the token of Forge")
				case !strings.Contains(r.URL, "page=2"):
					return forgetest.Response(200, `{"repositories":[{"full_name":"o/public","private":false},{"full_name":"o/cloud","private":true}]}`, "Link", `<`+repositories+`?page=2>; rel="next"`)
				}
				return forgetest.Response(200, list)
			}}
		env := forgetest.Environment()
		client := forge.FromActions(func(name string) string { return env[name] }, io.Discard)
		client.Transport = server
		var out bytes.Buffer
		err := runUpdates(t.Context(), args, client, server, &out, &out)
		return out.String(), err
	}
	const more = `{"repositories":[{"full_name":"o/homelab","private":true}]}`
	out, err := start(more, "private")
	if err != nil || !strings.HasPrefix(out, "o/cloud,o/homelab with secret-token: run") || strings.Contains(strings.ToLower(out), "cache") ||
		!strings.Contains(out, `[{"hostType":"docker","matchHost":"dhi.io","password":"hub-token","username":"jan"}]`) {
		t.Errorf("private: %v\n%s", err, out)
	}
	cache := filepath.Join(t.TempDir(), "cache")
	restored := filepath.Join(cache, "renovate", "entry")
	if err := errors.Join(os.MkdirAll(filepath.Dir(restored), 0o700), os.WriteFile(restored, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	out, err = start(more, "public", cache)
	if err != nil || !strings.HasPrefix(out, "o/public with secret-token: run") || !strings.Contains(out, cache+":/cache") || strings.Contains(out, "hub-token") {
		t.Errorf("public: %v\n%s", err, out)
	}
	for path, want := range map[string]os.FileMode{filepath.Dir(restored): 0o777, restored: 0o666} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v, %v", path, info.Mode(), err)
		}
	}
	t.Setenv("RESULT", "4")
	if _, err := start(more, "private"); err == nil {
		t.Error("a skipped repository did not fail the run")
	}
	for _, args := range [][]string{nil, {"all"}, {"private", cache}, {"public"}} {
		if _, err := start(more, args...); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("%q: %v", args, err)
		}
	}
}
