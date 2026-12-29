package build

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
)

// packageShelf stores packages and notes the inventories they are attested with.
type packageShelf struct {
	sync.Mutex
	stored, attested map[string]string
	err              error
}

func (s *packageShelf) PushPackage(_ context.Context, repository, artifactType, archive string) (string, error) {
	text, err := os.ReadFile(archive)
	s.Lock()
	defer s.Unlock()
	s.stored[repository] = artifactType + " " + string(text)
	return "sha256:" + string(text), err
}

func (s *packageShelf) attest(_ context.Context, name, image string, sbom json.RawMessage) error {
	s.Lock()
	defer s.Unlock()
	s.attested[name+" "+image] = string(sbom)
	return s.err
}

func TestPublishPackages(t *testing.T) {
	packages := []Package{{Name: "one", Kind: "worker"}, {Name: "two", Kind: "data"}}
	for name, test := range map[string]struct {
		change func(directory string) error
		err    error
	}{
		"":                  {},
		"missing inventory": {change: func(directory string) error { return os.Remove(directory + "/one.spdx.json") }},
		"unexpected file":   {change: func(directory string) error { return os.WriteFile(directory+"/three.tar.gz", nil, 0o600) }},
		"huge inventory":    {change: func(directory string) error { return os.Truncate(directory+"/one.spdx.json", sbomLimit+1) }},
		"not attested":      {err: errors.New("no signature")},
	} {
		s, directory := &packageShelf{stored: map[string]string{}, attested: map[string]string{}, err: test.err}, t.TempDir()
		files(t, directory, "one.tar.gz", "code", "one.spdx.json", "inventory of one", "two.tar.gz", "data", "two.spdx.json", "inventory of two")
		if test.change != nil {
			if err := test.change(directory); err != nil {
				t.Fatal(err)
			}
		}
		got, err := PublishPackages(t.Context(), s, s.attest, "sphr2k/App", packages, directory)
		if name != "" {
			if err == nil || s.stored["ghcr.io/sphr2k/app/one"] != "" && test.err == nil {
				t.Errorf("%s: %v, stored %v", name, err, s.stored)
			}
			continue
		}
		const one, two = "ghcr.io/sphr2k/app/one", "ghcr.io/sphr2k/app/two"
		if err != nil || !maps.Equal(got, map[string]string{"one": one + "@sha256:code", "two": two + "@sha256:data"}) {
			t.Errorf("got %v, %v", got, err)
		}
		if want := map[string]string{one: packageTypes["worker"] + " code", two: packageTypes["data"] + " data"}; !maps.Equal(s.stored, want) {
			t.Errorf("stored %v", s.stored)
		}
		if want := map[string]string{"one " + got["one"]: "inventory of one", "two " + got["two"]: "inventory of two"}; !maps.Equal(s.attested, want) {
			t.Errorf("attested %v", s.attested)
		}
	}
}

func TestWhatAPlanBuilds(t *testing.T) {
	planned := func(kind product.Kind, targets ...product.Target) plan.Plan {
		return plan.Plan{Products: []plan.Product{{Kind: kind, Build: targets}}}
	}
	workers := planned(product.Workers, product.Target{Name: "one", Kind: "worker", Path: "one"}, product.Target{Name: "box", Kind: "image"})
	if packages, err := Packages(workers, ""); err != nil || !slices.Equal(packages, []Package{{Name: "one", Kind: "worker", Path: "one"}}) {
		t.Error(packages, err)
	}
	if box, err := WorkerImage(workers); err != nil || box.Name != "box" {
		t.Error(box, err)
	}
	if _, err := Packages(workers, "other"); err == nil {
		t.Error("found an unknown product")
	}
	if _, err := Packages(planned(product.Go, product.Target{Name: "app", Kind: "cli"}), ""); err == nil {
		t.Error("found packages of a CLI")
	}
	for _, other := range []plan.Plan{planned(product.Workers, product.Target{Name: "one", Kind: "worker"}), planned(product.Go, product.Target{Name: "app", Kind: "image"})} {
		if found, err := WorkerImage(other); err == nil {
			t.Errorf("found %v", found)
		}
	}
}
