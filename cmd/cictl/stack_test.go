package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/gittest"
)

func TestStackSelect(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("feat: a", gittest.Files("stacks/a/tofu/main.tf", "", "stacks/b/tofu/main.tf", ""))
	head := repo.Commit("feat: b", map[string]*string{"stacks/a/tofu/main.tf": new("changed"), "stacks/b/tofu/main.tf": nil, "platform.yaml": new("")})
	out, explanation, err := cictl(map[string]string{"GITHUB_SHA": head}, "stack", "select", "--repo", repo.Directory)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Stacks, Removed []string
		GitOps          bool
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || strings.Join(got.Stacks, " ") != "a" || strings.Join(got.Removed, " ") != "b" || !got.GitOps {
		t.Errorf("got %s, %v", out, err)
	}
	if !strings.Contains(explanation, "::warning::The stack b was removed") {
		t.Errorf("got %q", explanation)
	}
}

func TestStackSetupForAnApply(t *testing.T) {
	directory, export := t.TempDir(), filepath.Join(t.TempDir(), "env")
	for path, text := range map[string]string{"stacks/shared.tf": "backend", "stacks/web/tofu/main.tf": "", "stacks/web/release-pin.json": "is not read",
		"stacks/web/stack.json": `{"cliConfig":"delivery/x.tfrc","setup":{"applyEnv":["GH_TOKEN"]}}`} {
		path = filepath.Join(directory, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"FORGE_STACK": "web", "GITHUB_ENV": export, "GH_TOKEN": "token"}
	if _, _, err := cictl(env, "stack", "setup", "--apply", "--repo", directory); err != nil {
		t.Fatal(err)
	}
	if text, err := os.ReadFile(filepath.Join(directory, "stacks/web/tofu/shared.tf")); err != nil || string(text) != "backend" {
		t.Errorf("got %q, %v", text, err)
	}
	text, err := os.ReadFile(export)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"TF_CLI_ARGS_init<<", "-backend-config=key=web/terraform.tfstate\n", directory + "/delivery/x.tfrc\n", "GH_TOKEN<<", "\ntoken\n"} {
		if !strings.Contains(string(text), want) {
			t.Errorf("%q is missing in %s", want, text)
		}
	}
	for _, name := range []string{"", "..", "missing", "a/b"} {
		env["FORGE_STACK"] = name
		if _, _, err := cictl(env, "stack", "setup", "--apply", "--repo", directory); err == nil {
			t.Errorf("accepted the stack %q", name)
		}
	}
}

func TestStackModeOfAPullRequest(t *testing.T) {
	event := save(t, map[string]any{"pull_request": map[string]any{"number": 7}})
	out, _, err := cictl(map[string]string{"GITHUB_EVENT_NAME": "pull_request", "GITHUB_EVENT_PATH": event}, "stack", "mode")
	if err != nil || !strings.Contains(out, `"command": "plan"`) || !strings.Contains(out, `"pullRequest": 7`) {
		t.Errorf("got %s, %v", out, err)
	}
}
