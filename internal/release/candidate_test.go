package release

import (
	"errors"
	"testing"

	"github.com/sphr2k/ci/internal/record"
)

func TestQualifyStoresNothingForAnUnfitCandidate(t *testing.T) {
	for name, change := range map[string]func(w *world, r *record.Release){
		"evidence is missing": func(w *world, _ *record.Release) { w.broken["artifacts"] = errors.New("no evidence") },
		"stale commit":        func(w *world, _ *record.Release) { w.main = append(w.main, newer) },
		"another repository":  func(_ *world, r *record.Release) { r.Repository = "sphr2k/other" },
	} {
		w, candidate := newWorld(t, older), workers(t, older, "11")
		change(w, &candidate)
		if _, err := w.publisher("sphr2k/mcp").qualify(t.Context(), candidate); err == nil || len(w.writes) != 0 {
			t.Errorf("%s: %v, wrote %q", name, err, w.writes)
		}
	}
	versioned := platform(t)
	w := newWorld(t, versioned.Source)
	if _, err := w.publisher(versioned.Repository).qualify(t.Context(), versioned); err == nil || len(w.writes) != 0 {
		t.Errorf("a versioned release: %v, wrote %q", err, w.writes)
	}
	w = newWorld(t, older)
	digest, err := w.publisher("sphr2k/mcp").qualify(t.Context(), workers(t, older, "11"))
	if err != nil || w.stored[digest] == nil || w.tags[mcp+":main"] != "" {
		t.Errorf("got %s, %v, %v", digest, err, w.tags)
	}
}
