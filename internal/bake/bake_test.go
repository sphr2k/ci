package bake

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// machine stands for docker and the registry.
type machine struct {
	t        *testing.T
	file     map[string]any
	digests  map[string]string            // by target, as docker reports them
	stored   map[string]map[string]string // platforms by digest
	commands []string
	fail     string
	late     int // pulls that find nothing yet
}

func (m *machine) docker(_ context.Context, args ...string) ([]byte, error) {
	command := strings.Join(args, " ")
	if m.fail != "" && strings.Contains(command, m.fail) {
		return nil, errors.New("docker failed")
	}
	if slices.Contains(args, "--print") {
		return json.Marshal(map[string]any{"target": m.file})
	}
	if args[0] == "pull" && m.late > 0 {
		m.late--
		return nil, errors.New("manifest unknown")
	}
	m.commands = append(m.commands, command)
	if at := slices.Index(args, "--metadata-file"); at >= 0 {
		report := map[string]any{"buildx.build.warnings": []string{}}
		for name, digest := range m.digests {
			report[name] = map[string]any{"containerimage.digest": digest, "image.name": "x"}
		}
		text, err := json.Marshal(report)
		if err != nil {
			return nil, err
		}
		return nil, os.WriteFile(args[at+1], text, 0o600)
	}
	return nil, nil
}

func (m *machine) describe(_ context.Context, repository, digest string) (string, map[string]string, error) {
	platforms, exists := m.stored[digest]
	if !strings.HasPrefix(repository, "ghcr.io/sphr2k/app/") || !exists {
		return "", nil, errors.New("not found")
	}
	if platforms == nil {
		return "manifest", nil, nil
	}
	return "index", m.stored[digest], nil
}

func entry(tag string, platforms ...string) map[string]any {
	return map[string]any{"tags": []string{tag}, "platforms": platforms}
}

func start(t *testing.T) (*machine, Builder) {
	m := &machine{t: t, file: map[string]any{"one": entry("ghcr.io/sphr2k/app/one:v1.0.0", "linux/amd64", "linux/arm64"), "two": entry("ghcr.io/sphr2k/app/two:v1.0.0", "linux/amd64")},
		digests: map[string]string{"one": "sha256:1", "two": "sha256:2"},
		stored:  map[string]map[string]string{"sha256:1": {"linux/amd64": "sha256:1a", "linux/arm64": "sha256:1b"}, "sha256:2": {"linux/amd64": "sha256:2a"}}}
	return m, Builder{File: "docker-bake.hcl", Version: "v1.0.0", Repository: "sphr2k/app", Commit: "c", Platform: "linux/amd64", Docker: m.docker, Describe: m.describe, Wait: []time.Duration{0, 0}}
}

func TestPushBuildsOnceAndLoadsWhatItHasPushed(t *testing.T) {
	m, b := start(t)
	images, err := b.Push(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(images) != 2 || images[0].Reference != "ghcr.io/sphr2k/app/one@sha256:1" || images[0].Tested != "sha256:1a" || images[1].Reference != "ghcr.io/sphr2k/app/two@sha256:2" {
		t.Errorf("got %+v", images)
	}
	build := m.commands[0]
	for _, part := range []string{"push-by-digest=true", "push=true", "--set one.tags=ghcr.io/sphr2k/app/one ", "--set two.tags=ghcr.io/sphr2k/app/two", "--provenance=false", "image.revision=c"} {
		if !strings.Contains(build+" ", part) {
			t.Errorf("%q is missing in %s", part, build)
		}
	}
	if strings.Contains(build, "v1.0.0") {
		t.Errorf("the version is visible before the tests: %s", build)
	}
	if want := []string{"pull --quiet --platform linux/amd64 ghcr.io/sphr2k/app/one@sha256:1a", "tag ghcr.io/sphr2k/app/one@sha256:1a ghcr.io/sphr2k/app/one:v1.0.0",
		"pull --quiet --platform linux/amd64 ghcr.io/sphr2k/app/two@sha256:2a", "tag ghcr.io/sphr2k/app/two@sha256:2a ghcr.io/sphr2k/app/two:v1.0.0"}; !slices.Equal(m.commands[1:], want) {
		t.Errorf("got %q", m.commands[1:])
	}
}

func TestASinglePlatformHasNoIndex(t *testing.T) {
	m, b := start(t)
	m.stored["sha256:2"] = nil
	images, err := b.Push(t.Context())
	if err != nil || images[1].Tested != "sha256:2" || !slices.Equal(images[1].Platforms, []string{"linux/amd64"}) {
		t.Errorf("got %+v, %v", images, err)
	}
	m, b = start(t)
	m.stored["sha256:1"] = nil
	if images, err := b.Push(t.Context()); err == nil {
		t.Errorf("one of two platforms is missing: %+v", images)
	}
}

func TestTheRegistryShowsAnImageLate(t *testing.T) {
	m, b := start(t)
	m.late = 2
	if images, err := b.Push(t.Context()); err != nil || len(images) != 2 {
		t.Errorf("got %+v, %v", images, err)
	}
	m, b = start(t)
	m.late = 3
	if _, err := b.Push(t.Context()); err == nil {
		t.Error("never gives up")
	}
}

func TestPushRefuses(t *testing.T) {
	for name, change := range map[string]func(m *machine, b *Builder){
		"no tag": func(m *machine, _ *Builder) { m.file["one"] = map[string]any{"platforms": []string{"linux/amd64"}} },
		"latest too": func(m *machine, _ *Builder) {
			m.file["one"] = map[string]any{"platforms": []string{"linux/amd64"}, "tags": []string{"ghcr.io/sphr2k/app/one:v1.0.0", "ghcr.io/sphr2k/app/one:latest"}}
		},
		"fixed tag":        func(m *machine, _ *Builder) { m.file["one"] = entry("ghcr.io/sphr2k/app/one:latest", "linux/amd64") },
		"another registry": func(m *machine, _ *Builder) { m.file["one"] = entry("docker.io/sphr2k/one:v1.0.0", "linux/amd64") },
		"same image":       func(m *machine, _ *Builder) { m.file["one"] = m.file["two"] },
		"no platforms":     func(m *machine, _ *Builder) { m.file["one"] = entry("ghcr.io/sphr2k/app/one:v1.0.0") },
		"no images":        func(m *machine, _ *Builder) { m.file = nil },
	} {
		m, b := start(t)
		change(m, &b)
		if _, err := b.Push(t.Context()); err == nil || len(m.commands) != 0 {
			t.Errorf("%s: %v, ran %q", name, err, m.commands)
		}
	}
	for name, change := range map[string]func(m *machine, b *Builder){
		"no digest":              func(m *machine, _ *Builder) { delete(m.digests, "two") },
		"not in the registry":    func(m *machine, _ *Builder) { delete(m.stored, "sha256:2") },
		"missing platform":       func(m *machine, _ *Builder) { delete(m.stored["sha256:1"], "linux/arm64") },
		"nothing to test":        func(_ *machine, b *Builder) { b.Platform = "linux/arm64" },
		"image cannot be loaded": func(m *machine, _ *Builder) { m.fail = "pull" },
		"build fails":            func(m *machine, _ *Builder) { m.fail = "push-by-digest" },
	} {
		m, b := start(t)
		change(m, &b)
		if images, err := b.Push(t.Context()); err == nil || images != nil {
			t.Errorf("%s: %+v, %v", name, images, err)
		}
	}
}

func TestAPullRequestPushesNothing(t *testing.T) {
	m, b := start(t)
	if err := errors.Join(b.Load(t.Context()), b.Check(t.Context())); err != nil {
		t.Fatal(err)
	}
	if len(m.commands) != 2 || !strings.HasSuffix(m.commands[0], "--set *.platform=linux/amd64 --load") || !strings.HasSuffix(m.commands[1], "--set *.output=type=cacheonly") {
		t.Errorf("got %q", m.commands)
	}
}
