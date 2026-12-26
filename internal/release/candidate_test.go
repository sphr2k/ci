package release

import (
	"context"
	"errors"
	"testing"

	"github.com/sphr2k/ci/internal/record"
)

// shelf describes the artifacts of one release.
type shelf struct{ record.Release }

func (s shelf) Describe(_ context.Context, repository, digest string) (string, map[string]string, error) {
	for _, artifact := range s.Artifacts {
		if artifact.Repository == repository && artifact.Digest == digest {
			return artifact.MediaType, artifact.Platforms, nil
		}
	}
	return "", nil, errors.New("no such artifact")
}

func TestAssembleGivesThePublishedRecord(t *testing.T) {
	for name, repository := range map[string]string{"platform-v0.13.0": "sphr2k/platform", "quadlet-provider-v0.1.1": "sphr2k/platform", "mcp-v0.4.0": "sphr2k/mcp", "images": "example/app"} {
		want := load(t, name, repository)
		components := map[string]Component{}
		for name, artifact := range want.Artifacts {
			components[name] = Component{artifact.Signer.Workflow, artifact.Repository + "@" + artifact.Digest}
		}
		base := want
		base.Artifacts = nil
		got, err := Assemble(t.Context(), shelf{want}, base, components)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		one, _ := want.Encode()
		if other, err := got.Encode(); err != nil || string(one) != string(other) {
			t.Errorf("%s: another record, %v", name, err)
		}
		// A builder of another kind of release does not fit.
		for name, component := range components {
			component.Builder = record.Finalizer
			components[name] = component
		}
		if _, err := Assemble(t.Context(), shelf{want}, base, components); err == nil {
			t.Errorf("%s: accepted another builder", name)
		}
	}
}

func TestQualifyStoresNothingForAnUnfitCandidate(t *testing.T) {
	for name, change := range map[string]func(w *world, r *record.Release){
		"evidence is missing": func(w *world, _ *record.Release) { w.broken["artifacts"] = errors.New("no evidence") },
		"stale commit":        func(w *world, _ *record.Release) { w.main = append(w.main, newer) },
		"another repository":  func(_ *world, r *record.Release) { r.Repository = "sphr2k/other" },
	} {
		w, candidate := newWorld(t, older), workers(t, older, "11")
		change(w, &candidate)
		if _, err := w.publisher("sphr2k/mcp").Qualify(t.Context(), candidate); err == nil || len(w.writes) != 0 {
			t.Errorf("%s: %v, wrote %q", name, err, w.writes)
		}
	}
	versioned := platform(t)
	w := newWorld(t, versioned.Source)
	if _, err := w.publisher(versioned.Repository).Qualify(t.Context(), versioned); err == nil || len(w.writes) != 0 {
		t.Errorf("a versioned release: %v, wrote %q", err, w.writes)
	}
	w = newWorld(t, older)
	digest, err := w.publisher("sphr2k/mcp").Qualify(t.Context(), workers(t, older, "11"))
	if err != nil || w.stored[digest] == nil || w.tags[mcp+":main"] != "" {
		t.Errorf("got %s, %v, %v", digest, err, w.tags)
	}
}
