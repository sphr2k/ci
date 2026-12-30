package build

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sphr2k/ci/internal/gittest"
	"github.com/sphr2k/ci/internal/record"
)

const goMod = "module example.test/fixture\n\ngo 1.27.0\n"

const cliSource = `package main

import (
	"encoding/json"
	"os"
)

var version, sourceRevision = "dev", "unknown"

func main() {
	switch os.Args[1] {
	case "--version":
	case "--build-info":
		_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"name": "fixture", "version": version, "sourceRevision": sourceRevision})
	default:
		os.Exit(1)
	}
}
`

func builder(t *testing.T, directory, version string) Product {
	return Product{Module: directory, Version: version, Repository: "sphr2k/app", Commit: strings.Repeat("a", 40), Run: Exec(t.Output())}
}

func contents(t *testing.T, directory string) map[string]string {
	t.Helper()
	result := map[string]string{}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		result[entry.Name()] = string(data)
	}
	return result
}

func TestCLI(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("feat: fixture", gittest.Files("go.mod", goMod, "cmd/fixture/main.go", cliSource))
	p := builder(t, repo.Directory, "v0.1.0")
	first, second := filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "second")
	for _, output := range []string{first, second} {
		if err := p.CLI(t.Context(), "./cmd/fixture", "fixture", output); err != nil {
			t.Fatal(err)
		}
	}
	if !maps.Equal(contents(t, first), contents(t, second)) {
		t.Error("the same commit gives other bytes")
	}
	if err := p.SmokeCLI(t.Context(), first, "fixture"); err != nil {
		t.Error(err)
	}
	commit, err := p.Run(t.Context(), Command{Directory: repo.Directory, Name: "git", Args: []string{"show", "--no-patch", "--format=%ct"}})
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := gzip.NewReader(strings.NewReader(contents(t, first)["fixture_linux_arm64.tar.gz"]))
	if err != nil {
		t.Fatal(err)
	}
	if entry, err := tar.NewReader(compressed).Next(); err != nil || fmt.Sprintln(entry.ModTime.Unix()) != string(commit) {
		t.Errorf("the file is from %v, the commit from %s, %v", entry, commit, err)
	}
	for name, other := range map[string]Product{"version": builder(t, "", "v0.2.0"), "commit": {Version: "v0.1.0", Commit: "b", Run: p.Run}} {
		if err := other.SmokeCLI(t.Context(), first, "fixture"); err == nil {
			t.Errorf("accepted another %s", name)
		}
	}
	// Pull requests have no version.
	p.Version = ""
	output := filepath.Join(t.TempDir(), "pr")
	if err := errors.Join(p.CLI(t.Context(), "./cmd/fixture", "fixture", output), p.SmokeCLI(t.Context(), output, "fixture")); err != nil {
		t.Error(err)
	}
	if _, err := p.PublishCLI(t.Context(), &shelf{}, output, "fixture"); err == nil {
		t.Error("published an artifact without a version")
	}
}

// shelf notes what is published.
type shelf struct {
	repository string
	index      Index
}

func (s *shelf) PushFiles(_ context.Context, repository string, index Index) (string, error) {
	s.repository, s.index = repository, index
	return "sha256:1", nil
}

// archives writes a complete set, with one changed file.
func archives(t *testing.T, change func(path string)) string {
	directory := t.TempDir()
	executable := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(executable, []byte("program"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range cliFiles(directory, "app") {
		if err := pack(executable, "app", path, time.Unix(1, 0)); err != nil {
			t.Fatal(err)
		}
	}
	change(filepath.Join(directory, "app_linux_amd64.tar.gz"))
	return directory
}

func TestPublishCLI(t *testing.T) {
	p, s := builder(t, "", "v0.1.0"), &shelf{}
	got, err := p.PublishCLI(t.Context(), s, archives(t, func(string) {}), "app")
	if err != nil || !maps.Equal(got, map[string]string{"cli": "ghcr.io/sphr2k/app-cli@sha256:1"}) {
		t.Errorf("got %v, %v", got, err)
	}
	if s.index.Version != "v0.1.0" || s.index.Commit != p.Commit || !slices.Equal(sorted(s.index.Files), []string{"darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64"}) {
		t.Errorf("got %+v", s.index)
	}
	entry := func(name string, mode int64, size int, more ...string) func(string) {
		return func(path string) {
			var text bytes.Buffer
			compressed := gzip.NewWriter(&text)
			archive := tar.NewWriter(compressed)
			for _, name := range append([]string{name}, more...) {
				_ = archive.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: mode, Size: int64(size)})
				_, _ = archive.Write(make([]byte, size))
			}
			_ = errors.Join(archive.Close(), compressed.Close())
			_ = os.WriteFile(path, text.Bytes(), 0o600)
		}
	}
	for name, change := range map[string]func(string){
		"missing file": func(path string) { _ = os.Remove(path) },
		"more files":   func(path string) { _ = os.WriteFile(path+".sig", nil, 0o600) },
		"link": func(path string) {
			_ = os.Remove(path)
			_ = os.Symlink(strings.Replace(path, "amd64", "arm64", 1), path)
		},
		"no archive":     func(path string) { _ = os.WriteFile(path, []byte("x"), 0o600) },
		"another name":   entry("../app", 0o755, 1),
		"not executable": entry("app", 0o644, 1),
		"empty":          entry("app", 0o755, 0),
		"two entries":    entry("app", 0o755, 1, "more"),
	} {
		s := &shelf{}
		if _, err := p.PublishCLI(t.Context(), s, archives(t, change), "app"); err == nil || s.repository != "" {
			t.Errorf("%s: published, %v", name, err)
		}
	}
	for _, name := range []string{"", "../app", "a b"} {
		if err := p.CLI(t.Context(), "./cmd/app", name, t.TempDir()+"/out"); err == nil {
			t.Errorf("built a binary called %q", name)
		}
	}
}

const builderSource = `package main

import (
	"flag"
	"os"
)

func main() {
	check := flag.Bool("check", false, "")
	version := flag.String("version", "", "")
	output := flag.String("output", "", "")
	flag.Parse()
	if *check {
		_ = os.WriteFile("checked", nil, 0o600)
		return
	}
	if err := os.WriteFile(*output, []byte(*version+" for "+os.Getenv("GOOS")+"/"+os.Getenv("GOARCH")), 0o700); err != nil {
		os.Exit(1)
	}
}
`

func TestProvider(t *testing.T) {
	module, output := t.TempDir(), filepath.Join(t.TempDir(), "packages")
	for name, text := range map[string]string{"go.mod": goMod, "main.go": builderSource} {
		if err := os.WriteFile(filepath.Join(module, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := builder(t, module, "v0.1.0")
	for n, platform := range record.Platforms(record.Provider) {
		if err := p.Provider(t.Context(), "app", platform, output); err != nil {
			t.Fatal(err)
		}
		_, err := os.Stat(filepath.Join(module, "checked"))
		if checked := err == nil; checked != (n > 0) { // darwin/arm64, linux/amd64, linux/arm64
			t.Errorf("after %s, checked is %t", platform, checked)
		}
	}
	if err := errors.Join(os.Remove(filepath.Join(module, "checked")), p.CheckProvider(t.Context())); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(module, "checked")); err != nil {
		t.Error(err)
	}
	archive, err := zip.OpenReader(filepath.Join(output, "terraform-provider-app_0.1.0_linux_arm64.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = archive.Close() }()
	file, err := archive.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := io.ReadAll(file); string(text) != "0.1.0 for linux/arm64" || archive.File[0].Name != "terraform-provider-app_v0.1.0" {
		t.Errorf("got %s with %q", archive.File[0].Name, text)
	}
	s := &shelf{}
	got, err := p.PublishProvider(t.Context(), s, output, "app")
	if err != nil || !maps.Equal(got, map[string]string{"terraform-provider-app": "ghcr.io/sphr2k/app/terraform-provider-app@sha256:1"}) || len(s.index.Files) != 3 {
		t.Errorf("got %v, %v, %+v", got, err, s.index)
	}

	if _, found := p.providerFiles(output, "app")[native()]; found {
		address := "registry.opentofu.org/ci/app"
		schema := `{"provider_schemas":{"` + address + `":{}}}`
		p.Run = func(_ context.Context, c Command) ([]byte, error) {
			config, err := os.ReadFile(strings.TrimPrefix(c.Env[0], "TF_CLI_CONFIG_FILE="))
			if err != nil || !bytes.Contains(config, []byte("filesystem_mirror")) || c.Name != "tofu" {
				return nil, fmt.Errorf("unexpected %+v with %s", c, config)
			}
			return []byte(schema), nil
		}
		if err := p.SmokeProvider(t.Context(), output, "app"); err != nil {
			t.Error(err)
		}
		for _, schema = range []string{`{}`, `{"provider_schemas":{"other":{}}}`, `x`} {
			if err := p.SmokeProvider(t.Context(), output, "app"); err == nil {
				t.Errorf("accepted the schema %s", schema)
			}
		}
	}
	other := filepath.Join(output, "terraform-provider-app_0.1.0_linux_arm64.zip")
	for name, executable := range map[string]string{"another name": "terraform-provider-app_v0.2.0", "empty": "terraform-provider-app_v0.1.0"} {
		path := filepath.Join(t.TempDir(), executable)
		content := []byte("program")
		if name == "empty" {
			content = nil
		}
		if err := errors.Join(os.WriteFile(path, content, 0o700), os.Remove(other), zipped(path, other)); err != nil {
			t.Fatal(err)
		}
		if _, err := p.PublishProvider(t.Context(), &shelf{}, output, "app"); err == nil {
			t.Errorf("%s: published", name)
		}
	}
	for name, platform := range map[string]string{"app": "windows/amd64", "../app": "linux/amd64"} {
		if err := p.Provider(t.Context(), name, platform, t.TempDir()); err == nil {
			t.Errorf("built %s for %s", name, platform)
		}
	}
}

func TestImage(t *testing.T) {
	reference := "sha256:" + strings.Repeat("1", 64)
	var commands []Command
	answer := func(c Command) string { return "ghcr.io/sphr2k/app@" + reference + "\n" }
	p := builder(t, "module", "v0.1.0")
	p.Run = func(_ context.Context, c Command) ([]byte, error) {
		commands = append(commands, c)
		return []byte(answer(c)), nil
	}
	got, err := p.Image(t.Context(), "runtime", "./cmd/server", "7-1")
	if err != nil || !maps.Equal(got, map[string]string{"runtime": "ghcr.io/sphr2k/app@" + reference}) {
		t.Fatal(got, err)
	}
	ko := commands[0]
	text := strings.Join(slices.Concat(ko.Env, []string{ko.Name}, ko.Args), " ")
	for _, part := range []string{"KO_DOCKER_REPO=ghcr.io/sphr2k/app ", "GOFLAGS='-ldflags=-s -w -X main.version=v0.1.0 -X main.sourceRevision=" + p.Commit + "'",
		"--platform=linux/amd64,linux/arm64", "--tags=candidate-7-1", "--image-label=org.opencontainers.image.version=v0.1.0", "--image-annotation=org.opencontainers.image.revision=" + p.Commit} {
		if !strings.Contains(text, part) {
			t.Errorf("%q is missing in %s", part, text)
		}
	}
	if ko.Directory != "module" || ko.Args[len(ko.Args)-1] != "./cmd/server" {
		t.Errorf("got %+v", ko)
	}
	answer = func(Command) string { return "ghcr.io/sphr2k/app:latest" }
	if _, err := p.Image(t.Context(), "runtime", "./cmd/server", "7-1"); err == nil {
		t.Error("accepted an image without a digest")
	}
	for name, version := range map[string]string{"": "v0.1.0", "runtime": ""} {
		p.Version = version
		if _, err := p.Image(t.Context(), name, "./cmd/server", "7-1"); err == nil {
			t.Errorf("built %q as %q", name, version)
		}
	}
}

func TestSmokeImage(t *testing.T) {
	platforms := map[string]string{"linux/" + runtime.GOARCH: "sha256:child"}
	p := builder(t, "", "v0.1.0")
	labels := func(version, commit string) string {
		return `[{"Config":{"Labels":{"org.opencontainers.image.version":"` + version + `","org.opencontainers.image.revision":"` + commit + `"}}}]`
	}
	info := func(name string) string {
		return `{"name":"` + name + `","version":"v0.1.0","sourceRevision":"` + p.Commit + `"}`
	}
	for name, test := range map[string]struct {
		labels, info string
		works        bool
	}{
		"good":            {labels("v0.1.0", p.Commit), info("server"), true},
		"another version": {labels("v0.2.0", p.Commit), info("server"), false},
		"another commit":  {labels("v0.1.0", "b"), info("server"), false},
		"another program": {labels("v0.1.0", p.Commit), info("agent"), false},
		"no image":        {"[]", info("server"), false},
		"no information":  {labels("v0.1.0", p.Commit), "", false},
	} {
		started := false
		p.Run = func(_ context.Context, c Command) ([]byte, error) {
			if !slices.Contains(c.Args, "ghcr.io/sphr2k/app@sha256:child") {
				return nil, fmt.Errorf("unexpected %q", c.Args)
			}
			if c.Args[0] == "image" {
				return []byte(test.labels), nil
			}
			started = started || c.Args[0] == "run" && slices.Contains(c.Args, "--network=none") && slices.Contains(c.Args, "--read-only")
			return []byte(test.info), nil
		}
		if err := p.SmokeImage(t.Context(), "runtime", "./cmd/server", "sha256:index", platforms); (err == nil) != test.works || test.works && !started {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := p.SmokeImage(t.Context(), "runtime", "./cmd/server", "sha256:index", nil); err == nil {
		t.Error("started an image that does not exist")
	}
}
