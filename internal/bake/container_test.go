package bake

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const pushed = "ghcr.io/sphr2k/app/helper@sha256:1"

func container(t *testing.T) (*machine, Container) {
	m := &machine{t: t, digests: map[string]string{"image": "sha256:1"}}
	index := func(_ context.Context, repository, digest, platform string) (string, error) {
		if repository+"@"+digest != pushed || platform != "linux/amd64" {
			return "", errors.New("not found")
		}
		m.commands = append(m.commands, "index")
		return "sha256:2", nil
	}
	return m, Container{File: "helper/docker-bake.hcl", Repository: "ghcr.io/sphr2k/app/helper", Platform: "linux/amd64", Smoke: []string{"python3", "/app/smoke.py"},
		Docker: m.docker, Index: index, Wait: []time.Duration{0, 0}}
}

const locked = "run --rm --platform linux/amd64 --network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges "

func TestAContainerIsReleasedOnlyAfterItHasStarted(t *testing.T) {
	m, c := container(t)
	m.late = 2
	image, err := c.Push(t.Context())
	if err != nil || image != "ghcr.io/sphr2k/app/helper@sha256:2" {
		t.Fatal(image, err)
	}
	build := m.commands[0]
	for _, part := range []string{"--file helper/docker-bake.hcl ", "--provenance=false --sbom=false", "image.platform=linux/amd64", "push-by-digest=true", "image.tags=ghcr.io/sphr2k/app/helper ",
		"cache-from=type=registry,ref=ghcr.io/sphr2k/app/helper:layers", "cache-to=type=registry,mode=max,ref=ghcr.io/sphr2k/app/helper:layers"} {
		if !strings.Contains(build, part) {
			t.Errorf("%q is missing in %s", part, build)
		}
	}
	// The digest has to stay the same as long as the image does.
	if strings.Contains(build, "labels") {
		t.Errorf("the image names its commit: %s", build)
	}
	if want := []string{"pull --quiet --platform linux/amd64 " + pushed, locked + "--entrypoint python3 " + pushed + " /app/smoke.py", "index"}; !slices.Equal(m.commands[1:], want) {
		t.Errorf("got %q", m.commands[1:])
	}
}

func TestContainerRefuses(t *testing.T) {
	for name, change := range map[string]func(m *machine, c *Container){
		"build fails":     func(m *machine, _ *Container) { m.fail = "push-by-digest" },
		"no digest":       func(m *machine, _ *Container) { m.digests = nil },
		"never shown":     func(m *machine, _ *Container) { m.late = 3 },
		"does not start":  func(m *machine, _ *Container) { m.fail = "run" },
		"no command":      func(_ *machine, c *Container) { c.Smoke = nil },
		"index not found": func(m *machine, _ *Container) { m.digests["image"] = "sha256:3" },
	} {
		m, c := container(t)
		change(m, &c)
		if image, err := c.Push(t.Context()); err == nil || image != "" || slices.Contains(m.commands, "index") {
			t.Errorf("%s: %q, %v, ran %q", name, image, err, m.commands)
		}
		if name == "no digest" && len(m.commands) != 1 {
			t.Errorf("continues without a digest: %q", m.commands)
		}
	}
}

func TestAPullRequestOnlyStartsTheContainer(t *testing.T) {
	m, c := container(t)
	c.Smoke = []string{"", "--version"}
	if err := c.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if build := m.commands[0]; !strings.Contains(build, "--load") || strings.Contains(build, "push") || strings.Contains(build, "cache-to") {
		t.Errorf("got %s", build)
	}
	if want := []string{locked + "ghcr.io/sphr2k/app/helper:dev --version"}; !slices.Equal(m.commands[1:], want) {
		t.Errorf("got %q", m.commands[1:])
	}
	for _, step := range []string{"--load", "run"} {
		m, c = container(t)
		if m.fail = step; c.Load(t.Context()) == nil {
			t.Errorf("a failed %s passes", step)
		}
	}
}
