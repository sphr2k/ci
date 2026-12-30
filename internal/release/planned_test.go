package release

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/record"
)

// planned is the plan that builds the artifacts of a release.
func planned(kind product.Kind, release record.Release, decision plan.Decision) plan.Plan {
	item := plan.Product{Name: release.Product, Kind: kind, Release: decision}
	for _, name := range slices.Sorted(maps.Keys(release.Artifacts)) {
		target := product.Target{Name: name, Kind: map[string]string{record.GoCLI: "cli", record.GoImage: "image", record.Provider: "provider",
			record.Packages: "worker", record.Docker: "image", record.Images: "bake"}[release.Artifacts[name].Signer.Workflow]}
		if kind == product.Data {
			target.Kind = "data"
		}
		item.Build = append(item.Build, target)
	}
	if kind == product.Images {
		item.Build = []product.Target{{Name: "app", Kind: "bake"}}
	}
	return plan.Plan{Repository: release.Repository, Source: release.Source, Products: []plan.Product{item}}
}

// building is the decision to release this version.
func building(release record.Release) plan.Decision {
	return plan.Decision{Action: plan.Build, Version: release.Version, Tag: release.Tag(), Previous: release.Previous, Breaking: release.Breaking, Notes: "- fix: a"}
}

func resultOf(t *testing.T, release record.Release, version string) Result {
	t.Helper()
	data, err := release.Encode()
	if err != nil {
		t.Fatal(err)
	}
	digest, err := record.Digest(data)
	if err != nil {
		t.Fatal(err)
	}
	return Result{version, release.Source, record.Location(release.Repository) + "@" + digest}
}

func TestReleaseOfAVersion(t *testing.T) {
	for name, test := range map[string]struct {
		repository string
		kind       product.Kind
	}{
		"platform-v0.13.0":        {"sphr2k/platform", product.Go},
		"quadlet-provider-v0.1.1": {"sphr2k/platform", product.Go},
		"neonops-v0.5.2":          {"sphr2k/neonops", product.Go},
		"images":                  {"example/app", product.Images},
	} {
		want := load(t, name, test.repository)
		w := newWorld(t, older, want.Source)
		got, err := w.job(want).Release(t.Context(), planned(test.kind, want, building(want)), want.Product, w.build(want))
		if err != nil || got != resultOf(t, want, want.Version) {
			t.Errorf("%s: got %+v, %v", name, got, err)
			continue
		}
		requireComplete(t, w, want, "- fix: a")
		if vouches := test.kind == product.Images; w.vouched != vouches {
			t.Errorf("%s: vouched for the artifacts: %t", name, w.vouched)
		}
	}
}

func TestAnInterruptedVersionIsCompletedByANewerCommit(t *testing.T) {
	release := platform(t)
	w := newWorld(t, release.Source)
	w.failAt = 9 // The publication on GitHub. Everything before it is done.
	if _, err := w.job(release).Release(t.Context(), planned(product.Go, release, building(release)), release.Product, w.build(release)); !errors.Is(err, errInjected) {
		t.Fatal(err)
	}
	w.failAt, w.main = 0, append(w.main, newer)
	recover := planned(product.Go, record.Release{Repository: release.Repository, Source: newer, Product: release.Product},
		plan.Decision{Action: plan.Recover, Version: release.Version, Tag: release.Tag(), ReleaseID: 1})
	p := w.job(release)
	p.Commit, p.Signer.Run.ID = newer, "77"
	if got, err := p.Release(t.Context(), recover, release.Product, nil); err != nil || got != resultOf(t, release, release.Version) {
		t.Errorf("got %+v, %v", got, err)
	}
	requireComplete(t, w, release, "- fix: a")
}

func TestReleaseOfWorkers(t *testing.T) {
	first := workers(t, older, "11")
	decision := plan.Decision{Action: plan.Build, Version: "v0.4.0", Tag: "v0.4.0", Notes: "- fix: b"}
	want := resultOf(t, first, "v0.4.0")
	for name, next := range map[string]struct {
		action plan.Action
		again  record.Release
	}{
		// All jobs run again, so the Workers are built again. The promoted ones stay the release of the commit.
		"another attempt": {plan.Build, workers(t, older, "12")},
		"a recovery":      {plan.Recover, record.Release{Repository: first.Repository, Source: older}},
	} {
		w := newWorld(t, older)
		// Record, signature, tag of the commit and channel are written, the draft is not.
		w.failAt = 5
		if _, err := w.job(first).Release(t.Context(), planned(product.Workers, first, decision), "", w.build(first)); !errors.Is(err, errInjected) {
			t.Fatal(err)
		}
		w.failAt = 0
		decision := decision
		decision.Action = next.action
		if got, err := w.job(next.again).Release(t.Context(), planned(product.Workers, next.again, decision), "", w.build(next.again)); err != nil || got != want {
			t.Errorf("%s: got %+v, %v, want %+v", name, got, err, want)
		}
		_, digest, _ := strings.Cut(want.Record, "@")
		for _, tag := range []string{"main", "v0.4.0", "sha-" + older} {
			if w.tags[mcp+":"+tag] != digest {
				t.Errorf("%s: %s is not the promoted release", name, tag)
			}
		}
	}
}

func TestDataIsReleasedAgainFromTheSameCommit(t *testing.T) {
	w := newWorld(t, older)
	for _, run := range []string{"21", "22"} {
		data := index(t, older, run)
		what := planned(product.Data, data, plan.Decision{Action: plan.Build, Channel: "stations-index-main"})
		got, err := w.job(data).Release(t.Context(), what, "", w.build(data))
		if want := resultOf(t, data, ""); err != nil || got != want || mcp+"@"+w.tags[mcp+":stations-index-main"] != want.Record {
			t.Errorf("got %+v, %v", got, err)
		}
	}
	if len(w.drafts) != 0 || w.tags[mcp+":main"] != "" {
		t.Error("data has no version")
	}
}

func TestNothingIsReleased(t *testing.T) {
	type change = func(w *world, p *Publisher, what *plan.Plan, built map[string]string)
	always := map[string]change{
		"no evidence": func(w *world, _ *Publisher, _ *plan.Plan, _ map[string]string) {
			w.broken["artifacts"] = errors.New("no evidence")
		},
		"another commit":     func(_ *world, _ *Publisher, what *plan.Plan, _ map[string]string) { what.Source = newer },
		"another repository": func(_ *world, _ *Publisher, what *plan.Plan, _ map[string]string) { what.Repository = "sphr2k/other" },
		"unknown product":    func(_ *world, _ *Publisher, what *plan.Plan, _ map[string]string) { what.Products[0].Name = "other" },
		"main has moved on":  func(w *world, _ *Publisher, _ *plan.Plan, _ map[string]string) { w.main = append(w.main, newer) },
		"another workflow":   func(_ *world, p *Publisher, _ *plan.Plan, _ map[string]string) { p.Signer.Workflow = record.GoCLI },
		"without a digest": func(_ *world, _ *Publisher, _ *plan.Plan, built map[string]string) {
			for name, image := range built {
				built[name], _, _ = strings.Cut(image, "@")
			}
		},
		"nothing planned": func(_ *world, _ *Publisher, what *plan.Plan, _ map[string]string) {
			what.Products[0].Release.Action = plan.None
		},
		"failed plan": func(_ *world, _ *Publisher, what *plan.Plan, _ map[string]string) {
			what.Products[0].Error = "conflict"
		},
	}
	declared := map[string]change{
		"missing artifact":    func(_ *world, _ *Publisher, _ *plan.Plan, built map[string]string) { delete(built, "bring") },
		"undeclared artifact": func(_ *world, _ *Publisher, _ *plan.Plan, built map[string]string) { built["other"] = built["bring"] },
	}
	// An image of a Bake file is signed by the release itself, and a signature cannot be taken back.
	reserved := map[string]change{
		"version of another digest": func(w *world, _ *Publisher, _ *plan.Plan, _ map[string]string) {
			w.tags["ghcr.io/example/app/web:v2.0.0"] = "sha256:" + strings.Repeat("0", 64)
		},
		"version already released": func(w *world, _ *Publisher, _ *plan.Plan, _ map[string]string) {
			w.drafts = []Reservation{{ID: 1, Tag: "v2.0.0"}}
		},
	}
	images := load(t, "images", "example/app")
	for _, test := range []struct {
		kind     product.Kind
		release  record.Release
		decision plan.Decision
		changes  []map[string]change
	}{
		{product.Workers, workers(t, older, "11"), plan.Decision{Action: plan.Build, Version: "v0.4.0", Tag: "v0.4.0"}, []map[string]change{always, declared}},
		{product.Images, images, building(images), []map[string]change{always, reserved}},
	} {
		for _, changes := range test.changes {
			for name, change := range changes {
				w := newWorld(t, test.release.Source)
				p, what, built := w.job(test.release), planned(test.kind, test.release, test.decision), w.build(test.release)
				change(w, &p, &what, built)
				_, err := p.Release(t.Context(), what, "", built)
				// Without evidence, vouching for the images is what came before.
				vouched := test.kind == product.Images && name == "no evidence"
				if err == nil || len(w.writes) != 0 && (!vouched || !slices.Equal(w.writes, []string{"vouch"})) {
					t.Errorf("%s, %s: %v, wrote %q", test.kind, name, err, w.writes)
				}
			}
		}
	}
}

func TestMatch(t *testing.T) {
	builders := func(kind product.Kind, name string, artifacts []string, targets ...product.Target) string {
		built := map[string]string{}
		for _, artifact := range artifacts {
			built[artifact] = "image"
		}
		found, err := Match(plan.Product{Name: name, Kind: kind, Build: targets}, built)
		if err != nil {
			return err.Error()
		}
		var result []string
		for _, name := range slices.Sorted(maps.Keys(found)) {
			result = append(result, name+"="+found[name].Builder[strings.LastIndex(found[name].Builder, "/")+1:])
		}
		return strings.Join(result, " ")
	}
	target := func(name, kind string) product.Target { return product.Target{Name: name, Kind: kind} }
	for got, want := range map[string]string{
		builders(product.Go, "app", []string{"cli", "server"}, target("app", "cli"), target("server", "image")): "cli=go-cli.yml server=go-oci.yml",
		builders(product.Go, "", []string{"cli", "runtime"}, target("app", "cli"), target("server", "image")):   "cli=go-cli.yml runtime=go-oci.yml",
		builders(product.Go, "p", []string{"terraform-provider-p"}, target("terraform-provider-p", "provider")): "terraform-provider-p=go-tofu-provider.yml",
		builders(product.Workers, "", []string{"a", "b"}, target("a", "worker"), target("b", "image")):          "a=build-oci-packages.yml b=docker-oci.yml",
		builders(product.Images, "", []string{"x", "y"}, target("app", "bake")):                                 "x=images.yml y=images.yml",
		builders(product.Go, "", nil, target("a", "other")):                                                     `unknown kind of artifact "other"`,
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestCollect(t *testing.T) {
	directory := t.TempDir()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("cli.json", `{"cli":"ghcr.io/a@sha256:1"}`)
	write("server.json", `{"server":"ghcr.io/b@sha256:2"}`)
	if got, err := Collect(directory); err != nil || !maps.Equal(got, map[string]string{"cli": "ghcr.io/a@sha256:1", "server": "ghcr.io/b@sha256:2"}) {
		t.Errorf("got %v, %v", got, err)
	}
	write("again.json", `{"cli":"ghcr.io/a@sha256:3"}`)
	if got, err := Collect(directory); err == nil {
		t.Errorf("chose one of two: %v", got)
	}
	write("again.json", "x")
	if got, err := Collect(directory); err == nil {
		t.Errorf("ignored a broken file: %v", got)
	}
	if got, err := Collect(""); err != nil || len(got) != 0 {
		t.Errorf("got %v, %v", got, err)
	}
}
