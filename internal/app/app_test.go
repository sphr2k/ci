package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/release"
)

type fake struct {
	tip    string
	found  *release.Reservation
	digest string
	steps  []string
	state  release.Reservation
}

func (f *fake) Main(context.Context) (string, error) { return f.tip, nil }
func (f *fake) Find(context.Context, string) (*release.Reservation, error) {
	return f.found, nil
}
func (f *fake) Release(context.Context, int64) (release.Reservation, error) { return f.state, nil }
func (f *fake) CreateDraft(_ context.Context, draft release.Reservation) (release.Reservation, error) {
	f.steps = append(f.steps, "draft "+draft.Tag)
	draft.ID = 2
	f.state = draft
	return draft, nil
}
func (f *fake) Delete(context.Context, int64) error {
	f.steps = append(f.steps, "delete")
	return nil
}
func (f *fake) Upload(_ context.Context, _ int64, path string) (string, error) {
	f.steps = append(f.steps, "upload "+filepath.Base(path))
	f.state.Assets++
	if f.digest != "" {
		return f.digest, nil
	}
	sum, err := hash(path)
	return "sha256:" + sum, err
}
func (f *fake) Publish(context.Context, int64, string, bool) error {
	f.steps = append(f.steps, "publish")
	f.state.Draft, f.state.Immutable = false, true
	return nil
}

func TestRelease(t *testing.T) {
	all := []string{"draft v0.1.0", "upload Hyper-0.1.0-mac-arm64.zip", "upload Hyper-0.1.0-mac-arm64.zip.sha256", "publish"}
	for _, test := range []struct {
		name, file string
		github     fake
		steps      []string
		failure    string
	}{
		{"first release", "Hyper-0.1.0-mac-arm64.zip", fake{tip: "c"}, all, ""},
		{"after an interrupted one", "Hyper-0.1.0-mac-arm64.zip", fake{tip: "c", found: &release.Reservation{ID: 1, Draft: true}}, append([]string{"delete"}, all...), ""},
		{"published before", "Hyper-0.1.0-mac-arm64.zip", fake{tip: "c", found: &release.Reservation{ID: 1}}, nil, "already released"},
		{"main has moved on", "Hyper-0.1.0-mac-arm64.zip", fake{tip: "d"}, nil, "main has moved on"},
		{"the build has ignored the version", "Hyper-0.0.0-mac-arm64.zip", fake{tip: "c"}, nil, "no such file"},
		{"damaged upload", "Hyper-0.1.0-mac-arm64.zip", fake{tip: "c", digest: "sha256:0"}, all[:2], "not stored"},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			if err := os.WriteFile(filepath.Join(directory, test.file), []byte("zip"), 0o600); err != nil {
				t.Fatal(err)
			}
			planned := plan.Plan{Repository: "sphr2k/hyper", Source: "c", Products: []plan.Product{{Kind: product.App,
				Build: []product.Target{{Name: "Hyper", Kind: "app"}}, Release: plan.Decision{Action: plan.Build, Version: "v0.1.0", Tag: "v0.1.0"}}}}
			err := Release(t.Context(), &test.github, planned, "sphr2k/hyper", "c", directory)
			if test.failure == "" && err != nil || test.failure != "" && (err == nil || !strings.Contains(err.Error(), test.failure)) {
				t.Errorf("got %v, want %q", err, test.failure)
			}
			if !slices.Equal(test.github.steps, test.steps) {
				t.Errorf("got %q, want %q", test.github.steps, test.steps)
			}
		})
	}
}
