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
