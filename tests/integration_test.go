//go:build integration

// Package tests checks the mise plugin of this repository against GHCR. Run it with `mise -E plugin run plugin-integration`.
package tests

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const (
	platform = `repository="ghcr.io/sphr2k/platform-cli", tag_prefix="v", ` +
		`digest="sha256:a84787479d83c83b62b0fa02a87c0b386e39ea967d4a4a1435e9688673ab3f5b"`
	signed = `source="sphr2k/platform", issuer="https://token.actions.githubusercontent.com", ` +
		`subject="https://github.com/sphr2k/ci/.github/workflows/%s@f1b785bfd471eb9a50c2fcfb7b44f68e6e8f3a31"`
	// GitHub TSA fixture from sphr2k/ci/actions/runs/49006457103.
	fixture = `repository="ghcr.io/sphr2k/ci-registry-probe", tag_prefix="v", ` +
		`digest="sha256:0fc1dab3dbd76d8e56c2ffb7c76acb63190d8bcc6848077c9447f9c09bcfe62a", ` +
		`source="sphr2k/ci", issuer="https://token.actions.githubusercontent.com", ` +
		`subject="https://github.com/sphr2k/ci/.github/workflows/cli-fixture.yml@b35e893cff195c716a3818b263af1baca2fe905b"`
)

// mise runs in a directory of its own, with nothing of the machine but its programs.
type mise struct {
	directory string
	env       []string
}

func start(t *testing.T) mise {
	t.Helper()
	m := mise{directory: t.TempDir()}
	m.env = slices.DeleteFunc(os.Environ(), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		return slices.Contains([]string{"GH_TOKEN", "GITHUB_TOKEN", "MISE_ENV"}, name)
	})
	for name, directory := range map[string]string{"MISE_DATA_DIR": "data", "MISE_CONFIG_DIR": "config", "MISE_CACHE_DIR": "cache",
		"MISE_STATE_DIR": "state", "DOCKER_CONFIG": "docker", "GH_CONFIG_DIR": "gh"} {
		m.env = append(m.env, name+"="+filepath.Join(m.directory, directory))
	}
	m.env = append(m.env, "MISE_YES=1")
	if err := os.Mkdir(filepath.Join(m.directory, "docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	return m
}

// run returns what mise prints, and in case of an error also its log.
func (m mise) run(ctx context.Context, args ...string) (string, error) {
	command := exec.CommandContext(ctx, "mise", args...)
	var log bytes.Buffer
	command.Dir, command.Env, command.Stderr = m.directory, m.env, &log
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("mise %s: %w\n%s%s", strings.Join(args, " "), err, output, &log)
	}
	return strings.TrimSpace(string(output)), nil
}

func (m mise) must(t *testing.T, args ...string) string {
	t.Helper()
	output, err := m.run(t.Context(), args...)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

func (m mise) configure(t *testing.T, config string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(m.directory, "mise.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	m.must(t, "trust")
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// It installs existing attested, immutable releases and never executes what it has downloaded with the plugin.
func TestInstall(t *testing.T) {
	plugin, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	m := start(t)
	config := "[tools]\noras = \"1.3.4\"\ngh = \"2.106.1\"\n" +
		`"oci:example" = {version="1.0.0-probe.49006457103.1", ` + fixture + "}\n" +
		`"oci:platformctl" = {version="0.1.0", ` + platform + ", " + fmt.Sprintf(signed, "go-cli.yml") + "}\n" +
		`"oci:pinned" = {version="0.1.0", binary="platformctl", verification="digest", ` + platform + "}\n"
	m.configure(t, config)
	m.must(t, "plugins", "link", "oci", plugin)
	m.must(t, "install")

	if got, want := string(read(t, m.must(t, "which", "example"))), fmt.Sprintf("fixture %s/%s\n", runtime.GOOS, runtime.GOARCH); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	path := m.must(t, "which", "platformctl")
	if info, err := os.Stat(path); err != nil || info.Mode()&0o111 == 0 {
		t.Errorf("%s is not executable: %v", path, err)
	}
	if !bytes.Equal(read(t, path), read(t, filepath.Join(m.directory, "data/installs/oci-pinned/0.1.0/bin/platformctl"))) {
		t.Error("the digest and the signature give different programs")
	}

	m.configure(t, config+`"oci:wrong" = {version="0.1.0", binary="platformctl", `+platform+", "+fmt.Sprintf(signed, "incorrect.yml")+"}\n")
	if _, err := m.run(t.Context(), "install", "oci:wrong@0.1.0"); err == nil || !strings.Contains(err.Error(), "no verified SLSA provenance") {
		t.Errorf("another signer: %v", err)
	}
}
