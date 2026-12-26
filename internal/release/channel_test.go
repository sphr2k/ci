package release

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/record"
)

const mcp = "ghcr.io/sphr2k/mcp-release"

// qualify stores a signed record, as the qualification does before the promotion.
func (w *world) qualify(release record.Release) string {
	w.t.Helper()
	data, err := release.Encode()
	if err != nil {
		w.t.Fatal(err)
	}
	digest, err := record.Digest(data)
	if err != nil {
		w.t.Fatal(err)
	}
	w.stored[digest] = data
	w.signed[release.Signer.Run.ID+"/"+release.Signer.Run.Attempt+"@"+digest] = true
	return digest
}

func workers(t *testing.T, commit, run string) record.Release {
	return rebuilt(load(t, "mcp-v0.4.0", "sphr2k/mcp"), commit, run)
}

func index(t *testing.T, commit, run string) record.Release {
	return rebuilt(load(t, "stations-index", "sphr2k/mcp"), commit, run)
}

func TestAdvance(t *testing.T) {
	w := newWorld(t, older)
	p := w.publisher("sphr2k/mcp")
	first := w.qualify(workers(t, older, "11"))
	if _, err := p.Advance(t.Context(), first, MainChannel); err != nil {
		t.Fatal(err)
	}
	w.main = append(w.main, newer)
	second := w.qualify(workers(t, newer, "12"))
	if _, err := p.Advance(t.Context(), second, MainChannel); err != nil {
		t.Fatal(err)
	}
	if w.tags[mcp+":main"] != second || w.tags[mcp+":sha-"+older] != first || w.tags[mcp+":sha-"+newer] != second {
		t.Errorf("got %v", w.tags)
	}
	count := len(w.writes)
	if _, err := p.Advance(t.Context(), second, MainChannel); err != nil || len(w.writes) != count {
		t.Errorf("a repeated promotion writes %q, %v", w.writes[count:], err)
	}
	// A rerun of the older release does not move the channel back.
	if _, err := p.Advance(t.Context(), first, MainChannel); err == nil || len(w.writes) != count {
		t.Errorf("went back: %v", err)
	}
	// Another build of the same commit cannot replace the released one.
	if _, err := p.Advance(t.Context(), w.qualify(workers(t, newer, "13")), MainChannel); err == nil || w.tags[mcp+":main"] != second {
		t.Errorf("replaced a release: %v", err)
	}
}

func TestDataRepeatsACommitInItsOwnChannel(t *testing.T) {
	w := newWorld(t, older)
	p := w.publisher("sphr2k/mcp")
	for _, run := range []string{"21", "22"} {
		digest := w.qualify(index(t, older, run))
		if _, err := p.Advance(t.Context(), digest, "stations-index-main"); err != nil || w.tags[mcp+":stations-index-main"] != digest {
			t.Errorf("run %s: %v", run, err)
		}
	}
	if w.tags[mcp+":sha-"+older] != "" || w.tags[mcp+":main"] != "" {
		t.Errorf("data took a tag of the Workers: %v", w.tags)
	}
	for _, channel := range []string{"", "-main", "latest", "v1.0.0"} {
		if _, err := p.Advance(t.Context(), w.qualify(index(t, older, "23")), channel); err == nil {
			t.Errorf("accepted the channel %q", channel)
		}
	}
}

func TestAdvanceRefuses(t *testing.T) {
	for name, change := range map[string]func(w *world, digest *string){
		"not signed":             func(w *world, _ *string) { clear(w.signed) },
		"unknown record":         func(_ *world, digest *string) { *digest = "sha256:" + strings.Repeat("0", 64) },
		"stale commit":           func(w *world, _ *string) { w.main = append(w.main, "0000000000000000000000000000000000000003") },
		"rewritten main":         func(w *world, _ *string) { w.main = []string{newer} },
		"unreadable main":        func(w *world, _ *string) { w.broken["main"] = errors.New("HTTP 500") },
		"unreadable registry":    func(w *world, _ *string) { w.broken["resolve"] = errors.New("HTTP 403") },
		"commit already named":   func(w *world, _ *string) { w.tags[mcp+":sha-"+newer] = "sha256:" + strings.Repeat("0", 64) },
		"previous is not signed": func(w *world, _ *string) { delete(w.signed, "11/1@"+w.tags[mcp+":main"]) },
	} {
		w := newWorld(t, older)
		p := w.publisher("sphr2k/mcp")
		if _, err := p.Advance(t.Context(), w.qualify(workers(t, older, "11")), MainChannel); err != nil {
			t.Fatal(err)
		}
		w.main = append(w.main, newer)
		digest := w.qualify(workers(t, newer, "12"))
		change(w, &digest)
		count := len(w.writes)
		if _, err := p.Advance(t.Context(), digest, MainChannel); err == nil || len(w.writes) != count {
			t.Errorf("%s: %v, wrote %q", name, err, w.writes[count:])
		}
	}
}

func TestAnInterruptedWorkerReleaseIsCompleted(t *testing.T) {
	run := func(w *world, digest string) error {
		p := w.publisher("sphr2k/mcp")
		if _, err := p.Advance(w.t.Context(), digest, MainChannel); err != nil {
			return err
		}
		_, named, err := p.Name(w.t.Context(), older, "v0.5.0", "notes")
		if err == nil && named != digest {
			w.t.Errorf("named %s", named)
		}
		return err
	}
	probe := newWorld(t, older)
	if err := run(probe, probe.qualify(workers(t, older, "11"))); err != nil {
		t.Fatal(err)
	}
	if want := []string{"tag " + mcp + ":sha-" + older, "tag " + mcp + ":main", "draft v0.5.0", "git tag v0.5.0", "tag " + mcp + ":v0.5.0", "publish"}; !slices.Equal(probe.writes, want) {
		t.Fatalf("got %q", probe.writes)
	}
	for step := range probe.writes {
		for _, after := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d, effective %t", step+1, after), func(t *testing.T) {
				w := newWorld(t, older)
				digest := w.qualify(workers(t, older, "11"))
				w.failAt, w.after = step+1, after
				if err := run(w, digest); !errors.Is(err, errInjected) {
					t.Fatal(err)
				}
				w.failAt = 0
				if len(w.drafts) == 0 {
					if err := run(w, digest); err != nil {
						t.Fatal(err)
					}
				} else {
					// A reservation is completed by any later run, at its own commit.
					w.main = append(w.main, newer)
					if source, named, err := w.publisher("sphr2k/mcp").Name(t.Context(), newer, "v0.5.0", "other notes"); err != nil || named != digest || source != older {
						t.Fatal(named, err)
					}
				}
				if len(w.drafts) != 1 || w.drafts[0].Draft || w.drafts[0].Commit != older || !strings.HasPrefix(w.drafts[0].Body, "notes\n") ||
					w.git["v0.5.0"] != older || w.tags[mcp+":v0.5.0"] != digest || w.tags[mcp+":main"] != digest {
					t.Errorf("got %+v, %v, %v", w.drafts, w.git, w.tags)
				}
			})
		}
	}
}

func TestNameReservesNothingWithoutAPromotedRelease(t *testing.T) {
	for name, change := range map[string]func(w *world, version *string){
		"not promoted":          func(w *world, _ *string) { delete(w.tags, mcp+":sha-"+older) },
		"not signed":            func(w *world, _ *string) { clear(w.signed) },
		"release of another":    func(w *world, _ *string) { w.tags[mcp+":sha-"+older] = w.qualify(workers(w.t, newer, "12")) },
		"registry tag is taken": func(w *world, _ *string) { w.tags[mcp+":v0.5.0"] = "sha256:" + strings.Repeat("0", 64) },
		"Git tag is taken":      func(w *world, _ *string) { w.git["v0.5.0"] = newer },
		"invalid version":       func(_ *world, version *string) { *version = "0.5.0" },
		"commit left main":      func(w *world, _ *string) { w.main = []string{newer} },
	} {
		w := newWorld(t, older)
		p := w.publisher("sphr2k/mcp")
		if _, err := p.Advance(t.Context(), w.qualify(workers(t, older, "11")), MainChannel); err != nil {
			t.Fatal(err)
		}
		version, count := "v0.5.0", len(w.writes)
		change(w, &version)
		if _, _, err := p.Name(t.Context(), older, version, "notes"); err == nil || len(w.writes) != count || len(w.drafts) != 0 {
			t.Errorf("%s: %v, wrote %q", name, err, w.writes[count:])
		}
	}
}

func TestNameDoesNotRepairAPublishedRelease(t *testing.T) {
	w := newWorld(t, older)
	p := w.publisher("sphr2k/mcp")
	if _, err := p.Advance(t.Context(), w.qualify(workers(t, older, "11")), MainChannel); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Name(t.Context(), older, "v0.5.0", "notes"); err != nil {
		t.Fatal(err)
	}
	count := len(w.writes)
	if _, _, err := p.Name(t.Context(), older, "v0.5.0", "notes"); err != nil || len(w.writes) != count {
		t.Errorf("a repeated run writes %q, %v", w.writes[count:], err)
	}
	delete(w.git, "v0.5.0")
	if _, _, err := p.Name(t.Context(), older, "v0.5.0", "notes"); err == nil || len(w.writes) != count {
		t.Errorf("a missing Git tag: %v, wrote %q", err, w.writes[count:])
	}
}

func TestAChannelHoldsNoVersionedRelease(t *testing.T) {
	release := platform(t)
	w := newWorld(t, release.Source)
	if _, err := w.publisher(release.Repository).Advance(t.Context(), w.qualify(release), MainChannel); err == nil || len(w.writes) != 0 {
		t.Errorf("%v, wrote %q", err, w.writes)
	}
}

func TestNameNoticesAMutableRelease(t *testing.T) {
	w := newWorld(t, older)
	w.mutable = true
	p := w.publisher("sphr2k/mcp")
	if _, err := p.Advance(t.Context(), w.qualify(workers(t, older, "11")), MainChannel); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Name(t.Context(), older, "v0.5.0", "notes"); err == nil {
		t.Error("accepted a mutable release")
	}
}

func TestAnotherWriterOfTheChannelIsNoticed(t *testing.T) {
	w := newWorld(t, older)
	digest, other := w.qualify(workers(t, older, "11")), "sha256:"+strings.Repeat("0", 64)
	w.onMain = func() { w.tags[mcp+":main"] = other }
	if _, err := w.publisher("sphr2k/mcp").Advance(t.Context(), digest, MainChannel); err == nil || w.tags[mcp+":main"] != other {
		t.Errorf("%v, got %s", err, w.tags[mcp+":main"])
	}
}
