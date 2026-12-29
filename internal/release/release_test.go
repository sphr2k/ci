package release

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/record"
)

const (
	older = "0000000000000000000000000000000000000001"
	newer = "0000000000000000000000000000000000000002"
)

func platform(t *testing.T) record.Release { return load(t, "platform-v0.13.0", "sphr2k/platform") }

// requireComplete checks what consumers of a version can see.
func requireComplete(t *testing.T, w *world, release record.Release, notes string) {
	t.Helper()
	data, err := release.Encode()
	if err != nil {
		t.Fatal(err)
	}
	digest, err := record.Digest(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(w.drafts) != 1 || w.drafts[0].Draft || w.drafts[0].Tag != release.Tag() || w.drafts[0].Commit != release.Source {
		t.Errorf("got releases %+v", w.drafts)
	}
	if body := w.drafts[0].Body; !strings.HasPrefix(body, notes) || strings.Contains(body, markerStart) || !strings.Contains(body, record.Location(release.Repository)+":"+release.RegistryTag()) {
		t.Errorf("got text %q", body)
	}
	if w.git[release.Tag()] != release.Source || w.tags[record.Location(release.Repository)+":"+release.RegistryTag()] != digest {
		t.Errorf("got Git tags %v and record %s", w.git, digest)
	}
	for name, artifact := range release.Artifacts {
		if w.tags[artifact.Repository+":"+artifactTag(artifact, release.Version)] != artifact.Digest {
			t.Errorf("%s has no version tag", name)
		}
	}
}

func TestPublish(t *testing.T) {
	for name, repository := range map[string]string{"platform-v0.13.0": "sphr2k/platform", "quadlet-provider-v0.1.1": "sphr2k/platform",
		"neonops-v0.5.2": "sphr2k/neonops", "images": "example/app"} {
		release := load(t, name, repository)
		w := newWorld(t, older, release.Source)
		w.mutable = name == "images"
		if err := w.publisher(repository).publish(t.Context(), release, "- fix: a"); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		requireComplete(t, w, release, "- fix: a")
		if w.latest != (name == "images") {
			t.Errorf("%s: latest is %t", name, w.latest)
		}
		if name == "quadlet-provider-v0.1.1" && w.tags["ghcr.io/sphr2k/platform/terraform-provider-quadlet:0.1.1"] == "" {
			t.Error("a provider needs its version without v")
		}
	}
}

// GitHub can answer without a tag that it has just created. The final check still has to see it.
func TestATagAppearsLate(t *testing.T) {
	release := load(t, "neonops-v0.5.2", "sphr2k/neonops")
	w := newWorld(t, older, release.Source)
	w.late = true
	if err := w.publisher(release.Repository).publish(t.Context(), release, "- fix: a"); err != nil {
		t.Fatal(err)
	}
	requireComplete(t, w, release, "- fix: a")
}

// Every write can fail, before or after it took effect. The next run then starts from what GitHub shows, as the planner
// does: it completes a draft, or builds and publishes the version again if nothing was reserved.
func TestAnInterruptedPublicationIsCompleted(t *testing.T) {
	release := platform(t)
	w := newWorld(t, release.Source)
	if err := w.publisher(release.Repository).publish(t.Context(), release, "notes"); err != nil {
		t.Fatal(err)
	}
	steps := w.writes
	if len(steps) != 9 {
		t.Fatalf("got %d writes: %q", len(steps), steps)
	}
	for step := range steps {
		for _, after := range []bool{false, true} {
			for _, moved := range []bool{false, true} {
				t.Run(fmt.Sprintf("%d %s, effective %t, main moved %t", step+1, steps[step], after, moved), func(t *testing.T) {
					w := newWorld(t, release.Source)
					w.failAt, w.after = step+1, after
					p := w.publisher(release.Repository)
					if err := p.publish(t.Context(), release, "notes"); !errors.Is(err, errInjected) {
						t.Fatal(err)
					}
					before := w.snapshot()
					w.failAt = 0
					if moved {
						w.main = append(w.main, newer)
					}
					want := release
					switch found, err := w.Find(t.Context(), release.Tag()); {
					case err != nil:
						t.Fatal(err)
					case found != nil:
						resumed, err := p.resume(t.Context(), found.ID)
						if err != nil {
							t.Fatal(err)
						}
						if resumed.Signer.Run != release.Signer.Run || resumed.Source != release.Source {
							t.Errorf("the record names another run or commit: %+v", resumed.Signer)
						}
					case moved:
						if err := p.publish(t.Context(), release, "notes"); !errors.Is(err, ErrStale) {
							t.Errorf("a stale commit allocates a version: %v", err)
						}
						want = rebuilt(release, newer, "77")
						fallthrough
					default:
						if !moved {
							want = rebuilt(release, release.Source, "77")
						}
						if err := p.publish(t.Context(), want, "notes"); err != nil {
							t.Fatal(err)
						}
					}
					requireComplete(t, w, want, "notes")
					for name, value := range before {
						if w.snapshot()[name] != value {
							t.Errorf("%s has moved", name)
						}
					}
					// Completing it once more changes nothing.
					count := len(w.writes)
					if _, err := p.resume(t.Context(), 1); err != nil || len(w.writes) != count {
						t.Errorf("a repeated run writes %q, %v", w.writes[count:], err)
					}
				})
			}
		}
	}
}

func TestNothingIsWrittenForAnUnfitCandidate(t *testing.T) {
	release := platform(t)
	cli := release.Artifacts["cli"]
	for name, change := range map[string]func(w *world, r *record.Release){
		"missing evidence":    func(w *world, _ *record.Release) { w.broken["artifacts"] = errors.New("no evidence") },
		"unreadable registry": func(w *world, _ *record.Release) { w.broken["resolve"] = errors.New("HTTP 403") },
		"unreadable main":     func(w *world, _ *record.Release) { w.broken["main"] = errors.New("HTTP 500") },
		"unreadable releases": func(w *world, _ *record.Release) { w.broken["find"] = errors.New("HTTP 500") },
		"unreadable Git tags": func(w *world, _ *record.Release) { w.broken["git"] = errors.New("HTTP 500") },
		"stale commit":        func(w *world, _ *record.Release) { w.main = append(w.main, newer) },
		"tag of another digest": func(w *world, _ *record.Release) {
			w.tags[cli.Repository+":v0.13.0"] = "sha256:" + strings.Repeat("0", 64)
		},
		"Git tag elsewhere":      func(w *world, _ *record.Release) { w.git["platform/v0.13.0"] = older },
		"already released":       func(w *world, _ *record.Release) { w.drafts = []Reservation{{ID: 1, Tag: "platform/v0.13.0"}} },
		"another repository":     func(_ *world, r *record.Release) { r.Repository = "sphr2k/other" },
		"incomplete candidate":   func(_ *world, r *record.Release) { r.Version = "" },
		"candidate of a channel": func(_ *world, r *record.Release) { *r = load(t, "stations-index", "sphr2k/mcp") },
	} {
		w, candidate := newWorld(t, release.Source), release
		change(w, &candidate)
		if err := w.publisher("sphr2k/platform").publish(t.Context(), candidate, "notes"); err == nil || len(w.writes) != 0 {
			t.Errorf("%s: %v, wrote %q", name, err, w.writes)
		}
	}
}

// Main can move while the artifacts are verified and signed. No version is reserved then.
func TestMainMovesBeforeTheReservation(t *testing.T) {
	release := platform(t)
	w := newWorld(t, release.Source)
	w.beforeSign = func() { w.main = append(w.main, newer) }
	if err := w.publisher(release.Repository).publish(t.Context(), release, "notes"); !errors.Is(err, ErrStale) || len(w.drafts) != 0 || len(w.git) != 0 {
		t.Errorf("%v, %+v", err, w.drafts)
	}
}

func TestResumeRefusesAChangedReservation(t *testing.T) {
	release := platform(t)
	forged := rebuilt(release, release.Source, "66")
	for name, change := range map[string]func(w *world, d *Reservation){
		"no record":           func(_ *world, d *Reservation) { d.Body = "notes" },
		"record not signed":   func(_ *world, d *Reservation) { d.Body = body(t, forged) },
		"broken record":       func(_ *world, d *Reservation) { d.Body = "x\n" + markerStart + "AAAA" + markerEnd },
		"another commit":      func(_ *world, d *Reservation) { d.Commit = older },
		"another tag":         func(_ *world, d *Reservation) { d.Tag = "platform/v0.14.0" },
		"prerelease":          func(_ *world, d *Reservation) { d.Prerelease = true },
		"commit left main":    func(w *world, _ *Reservation) { w.main = []string{newer} },
		"evidence is missing": func(w *world, _ *Reservation) { w.broken["artifacts"] = errors.New("no evidence") },
		"tag was taken": func(w *world, _ *Reservation) {
			w.tags["ghcr.io/sphr2k/platform/platform-operator:v0.13.0"] = "sha256:" + strings.Repeat("0", 64)
		},
	} {
		w := newWorld(t, older, release.Source)
		w.failAt = 4 // The Git tag. Everything before it is done.
		p := w.publisher(release.Repository)
		if err := p.publish(t.Context(), release, "notes"); !errors.Is(err, errInjected) || len(w.drafts) != 1 {
			t.Fatal(err, w.writes)
		}
		w.failAt = 0
		change(w, &w.drafts[0])
		count := len(w.writes)
		if _, err := p.resume(t.Context(), 1); err == nil || len(w.writes) != count {
			t.Errorf("%s: %v, wrote %q", name, err, w.writes[count:])
		}
	}
}

func body(t *testing.T, release record.Release) string {
	t.Helper()
	w := newWorld(t, release.Source)
	w.failAt = 4
	if err := w.publisher(release.Repository).publish(t.Context(), release, "notes"); !errors.Is(err, errInjected) {
		t.Fatal(err)
	}
	return w.drafts[0].Body
}

func TestNotesCannotForgeARecord(t *testing.T) {
	release := platform(t)
	w := newWorld(t, release.Source)
	w.failAt = 4
	p := w.publisher(release.Repository)
	if err := p.publish(t.Context(), release, "- fix: a\n"+markerStart+"AAAA"+markerEnd); !errors.Is(err, errInjected) {
		t.Fatal(err)
	}
	w.failAt = 0
	if resumed, err := p.resume(t.Context(), 1); err != nil || !maps.EqualFunc(resumed.Artifacts, release.Artifacts, func(a, b record.Artifact) bool { return a.Digest == b.Digest }) {
		t.Error(err)
	}
}

func TestAMutableReleaseIsNoticed(t *testing.T) {
	release := platform(t)
	w := newWorld(t, release.Source)
	w.mutable = true
	if err := w.publisher(release.Repository).publish(t.Context(), release, "notes"); err == nil {
		t.Error("accepted a mutable release of a public product")
	}
}

func TestOrderOfThePublication(t *testing.T) {
	release := platform(t)
	w := newWorld(t, release.Source)
	if err := w.publisher(release.Repository).publish(t.Context(), release, "notes"); err != nil {
		t.Fatal(err)
	}
	want := []string{"record", "sign", "draft platform/v0.13.0", "git tag platform/v0.13.0", "tag ghcr.io/sphr2k/platform-cli:v0.13.0",
		"tag ghcr.io/sphr2k/platform/platform-agent:v0.13.0", "tag ghcr.io/sphr2k/platform/platform-operator:v0.13.0",
		"tag ghcr.io/sphr2k/platform-release:platform-v0.13.0", "publish"}
	if !slices.Equal(w.writes, want) {
		t.Errorf("got %q", w.writes)
	}
}

func TestResumeChecksAPublishedRelease(t *testing.T) {
	release := platform(t)
	for name, change := range map[string]func(w *world){
		"assets":         func(w *world) { w.drafts[0].Assets = 1 },
		"no record":      func(w *world) { w.broken["pull"] = errors.New("HTTP 404") },
		"no Git tag":     func(w *world) { delete(w.git, release.Tag()) },
		"no version tag": func(w *world) { delete(w.tags, "ghcr.io/sphr2k/platform-cli:v0.13.0") },
	} {
		w := newWorld(t, release.Source)
		p := w.publisher(release.Repository)
		if err := p.publish(t.Context(), release, "notes"); err != nil {
			t.Fatal(err)
		}
		change(w)
		count := len(w.writes)
		if _, err := p.resume(t.Context(), 1); err == nil || len(w.writes) != count {
			t.Errorf("%s: %v, wrote %q", name, err, w.writes[count:])
		}
	}
}
