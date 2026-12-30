package proof

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/evidence/evidencetest"
	"github.com/sphr2k/ci/internal/record"
)

// published holds what ghcr.io returned for the evidence of three public releases, unchanged: a provider, scheduled data
// and one platform of a CLI. Their signatures are real.
func published(t *testing.T) (*evidencetest.Registry, Checker) {
	t.Helper()
	file, err := os.Open("testdata/registry.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	text, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	registry := &evidencetest.Registry{}
	if err := json.NewDecoder(text).Decode(registry); err != nil {
		t.Fatal(err)
	}
	return registry, Checker{Client: evidence.Client{Transport: registry}, Trust: evidencetest.Trust(t),
		Approved: func(context.Context, string) error { return nil }}
}

func load(t *testing.T, name, repository string) (record.Release, string) {
	t.Helper()
	data, err := os.ReadFile("../record/testdata/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	release, err := record.Decode(data, repository)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := record.Digest(data)
	if err != nil {
		t.Fatal(err)
	}
	return release, digest
}

const (
	provider = "quadlet-provider-v0.1.1"
	data     = "stations-index"
)

func both(t *testing.T, c Checker, release record.Release, digest string) error {
	return errors.Join(c.VerifyRecord(t.Context(), release, digest), c.VerifyArtifacts(t.Context(), release))
}

func cli(t *testing.T, c Checker, platform string) error {
	release, _ := load(t, "platform-v0.13.0", "sphr2k/platform")
	return check{c, release, release.Artifacts["cli"]}.verify(t.Context(), platform)
}

func TestPublishedReleases(t *testing.T) {
	_, c := published(t)
	for name, repository := range map[string]string{provider: "sphr2k/platform", data: "sphr2k/mcp"} {
		release, digest := load(t, name, repository)
		if err := both(t, c, release, digest); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := cli(t, c, "linux/amd64"); err != nil {
		t.Error(err)
	}
}

// Every single part is needed. Without it, the release is refused and not accepted with less evidence.
func TestEveryPartOfTheEvidenceIsNeeded(t *testing.T) {
	registry, c := published(t)
	first, firstDigest := load(t, provider, "sphr2k/platform")
	second, secondDigest := load(t, data, "sphr2k/mcp")
	for digest, content := range maps.Clone(registry.Content) {
		delete(registry.Content, digest)
		if errors.Join(both(t, c, first, firstDigest), both(t, c, second, secondDigest), cli(t, c, "linux/amd64")) == nil {
			t.Errorf("%s is not needed: %.80s", digest, content)
		}
		registry.Content[digest] = content
	}
}

func TestAnotherReleaseThanTheSignedOne(t *testing.T) {
	const zeros = "0000000000000000000000000000000000000000"
	_, c := published(t)
	for name, change := range map[string]func(r *record.Release, a *record.Artifact){
		"commit":   func(r *record.Release, a *record.Artifact) { r.Source, a.Source = zeros, zeros },
		"revision": func(r *record.Release, a *record.Artifact) { r.Signer.Revision, a.Signer.Revision = zeros, zeros },
		"run":      func(r *record.Release, a *record.Artifact) { r.Signer.Run.ID, a.Signer.Run.ID = "1", "1" },
		"attempt":  func(r *record.Release, a *record.Artifact) { r.Signer.Run.Attempt, a.Signer.Run.Attempt = "7", "7" },
		"version":  func(r *record.Release, _ *record.Artifact) { r.Version = "v0.1.2" },
		"platforms": func(_ *record.Release, a *record.Artifact) {
			a.Platforms["linux/amd64"], a.Platforms["linux/arm64"] = a.Platforms["linux/arm64"], a.Platforms["linux/amd64"]
		},
		"digest": func(_ *record.Release, a *record.Artifact) { a.Digest = a.Platforms["linux/amd64"] },
		"builder": func(_ *record.Release, a *record.Artifact) {
			a.Signer.Workflow = record.GoImage
			delete(a.Platforms, "darwin/arm64")
		},
	} {
		release, digest := load(t, provider, "sphr2k/platform")
		for key, artifact := range release.Artifacts {
			change(&release, &artifact)
			release.Artifacts[key] = artifact
		}
		if err := release.Validate(); err != nil {
			t.Errorf("%s: the test needs a valid release: %v", name, err)
		}
		if err := c.VerifyArtifacts(t.Context(), release); err == nil {
			t.Errorf("artifacts: accepted another %s", name)
		}
		if err := c.VerifyRecord(t.Context(), release, digest); err == nil && slices.Contains([]string{"commit", "revision", "run", "attempt"}, name) {
			t.Errorf("record: accepted another %s", name)
		}
	}
	// The qualifier signs which components it has checked.
	release, digest := load(t, data, "sphr2k/mcp")
	release.Artifacts["more"] = release.Artifacts[data]
	if err := c.VerifyRecord(t.Context(), release, digest); err == nil {
		t.Error("accepted a component that was not qualified")
	}
}

func TestTheSignerHasToBeOnMain(t *testing.T) {
	_, c := published(t)
	release, digest := load(t, data, "sphr2k/mcp")
	c.Approved = func(context.Context, string) error { return errors.New("not on main") }
	if c.VerifyRecord(t.Context(), release, digest) == nil || c.VerifyArtifacts(t.Context(), release) == nil {
		t.Error("accepted a revision that is not on main")
	}
}

type history struct {
	ancestor bool
	err      error
	reads    int
}

func (h *history) Main(context.Context) (string, error) { h.reads++; return "tip", h.err }
func (h *history) Ancestor(_ context.Context, older, newer string) (bool, error) {
	return h.ancestor && newer == "tip" && older != "tip", nil
}

func TestApprove(t *testing.T) {
	for name, test := range map[string]struct {
		history  history
		revision string
		want     bool
	}{
		"tip":        {history{}, "tip", true},
		"ancestor":   {history{ancestor: true}, "old", true},
		"fork":       {history{}, "old", false},
		"unreadable": {history{ancestor: true, err: errors.New("HTTP 500")}, "old", false},
	} {
		approve := Approve(&test.history)
		for range 2 {
			if err := approve(t.Context(), test.revision); (err == nil) != test.want {
				t.Errorf("%s: %v", name, err)
			}
		}
		if test.want && test.history.reads != 1 {
			t.Errorf("%s: read %d times", name, test.history.reads)
		}
	}
}
