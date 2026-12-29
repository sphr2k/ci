package proof_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	godigest "github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/proof"
	"github.com/sphr2k/ci/internal/record"
)

// index publishes an artifact with a manifest for each platform. An archive has a title.
func (p *place) index(repository, version, artifactType, layerType, title string, platforms ...string) string {
	index := ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
		Annotations: map[string]string{ocispec.AnnotationVersion: version, ocispec.AnnotationRevision: commit}}
	p.put(repository, "", ocispec.DescriptorEmptyJSON.Data)
	for _, platform := range platforms {
		os, architecture, _ := strings.Cut(platform, "/")
		content := repository + " for " + platform
		layer := ocispec.Descriptor{MediaType: layerType, Digest: godigest.FromString(content), Size: int64(len(content))}
		if title != "" {
			layer.Annotations = map[string]string{ocispec.AnnotationTitle: fmt.Sprintf(title, os, architecture)}
		}
		p.put(repository, "", []byte(content))
		digest := p.put(repository, ocispec.MediaTypeImageManifest, encode(p.t, ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: ocispec.MediaTypeImageManifest, ArtifactType: artifactType, Config: ocispec.DescriptorEmptyJSON, Layers: []ocispec.Descriptor{layer}}))
		index.Manifests = append(index.Manifests, ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: godigest.Digest(digest), Size: 1,
			Platform: &ocispec.Platform{OS: os, Architecture: architecture}})
	}
	return repository + "@" + p.put(repository, ocispec.MediaTypeImageIndex, encode(p.t, index))
}

// single stores an image for one platform, as BuildKit does: without an index.
func (p *place) single(repository, os, architecture string) string {
	config := encode(p.t, ocispec.Platform{OS: os, Architecture: architecture})
	p.put(repository, "", config)
	layer := ocispec.Descriptor{MediaType: oci, Digest: godigest.FromString("layer"), Size: int64(len("layer"))}
	p.put(repository, "", []byte("layer"))
	return repository + "@" + p.put(repository, ocispec.MediaTypeImageManifest, encode(p.t, ocispec.Manifest{Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest, Config: ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: godigest.FromBytes(config), Size: int64(len(config))}, Layers: []ocispec.Descriptor{layer}}))
}

// scanner stands for syft. It notes what it was asked for, and files have to exist.
type scanner struct {
	sync.Mutex
	files, images int
	text          string // replaces the document
	err           error
}

func (s *scanner) scan(_ context.Context, source string) (json.RawMessage, error) {
	s.Lock()
	defer s.Unlock()
	if path, file := strings.CutPrefix(source, "file:"); file {
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		s.files++
	} else if strings.HasPrefix(source, "registry:ghcr.io/") {
		s.images++
	}
	if s.text != "" {
		return json.RawMessage(s.text), s.err
	}
	text, _ := json.Marshal(map[string]any{"spdxVersion": "SPDX-2.3", "packages": contents})
	return text, s.err
}

func (p *place) attest(builder, name, image, version string, s *scanner) error {
	p.as(builder, "1")
	return p.issuer.Attest(p.t.Context(), name, image, version, s.scan)
}

const (
	gzip = "application/gzip"
	oci  = ocispec.MediaTypeImageLayerGzip
)

func TestAttestedArtifactsCanBeReleased(t *testing.T) {
	both := []string{"linux/amd64", "linux/arm64"}
	all := slices.Concat([]string{"darwin/amd64", "darwin/arm64"}, both)
	version := plan.Decision{Action: plan.Build, Version: "v0.1.0", Tag: "v0.1.0"}
	for name, test := range map[string]struct {
		build    func(p *place, s *scanner) (map[string]string, error)
		plan     plan.Plan
		releaser string
		files    int
		images   int
	}{
		"CLI and image": {func(p *place, s *scanner) (map[string]string, error) {
			built := map[string]string{"cli": p.index(image+"-cli", "v0.1.0", "application/vnd.mise.tool.v1", gzip, "app_%s_%s.tar.gz", all...),
				"runtime": p.index(image, "v0.1.0", "", oci, "", both...)}
			return built, errors.Join(p.attest(record.GoCLI, "cli", built["cli"], "v0.1.0", s), p.attest(record.GoImage, "runtime", built["runtime"], "v0.1.0", s))
		}, planned(product.Go, "", version, product.Target{Name: "app", Kind: "cli"}, product.Target{Name: "server", Kind: "image"}), record.Finalizer, 4, 2},
		"provider": {func(p *place, s *scanner) (map[string]string, error) {
			const name = "terraform-provider-app"
			built := p.index(image+"/"+name, "v0.1.0", "application/vnd.opentofu.provider-target", "archive/zip", name+"_%s_%s.zip", "darwin/arm64", "linux/amd64", "linux/arm64")
			return map[string]string{name: built}, p.attest(record.Provider, name, built, "v0.1.0", s)
		}, planned(product.Go, "app", plan.Decision{Action: plan.Build, Version: "v0.1.0", Tag: "app/v0.1.0"}, product.Target{Name: "terraform-provider-app", Kind: "provider"}), record.Finalizer, 3, 0},
		"Bake images": {func(p *place, s *scanner) (map[string]string, error) {
			built := map[string]string{"one": p.index(image+"/one", "", "", oci, "", both...), "two": p.index(image+"/two", "", "", oci, "", both...)}
			return built, nil // The release signs them.
		}, planned(product.Images, "", version, product.Target{Name: "app", Kind: "bake"}), record.Images, 0, 0},
		"Bake images with and without an index": {func(p *place, s *scanner) (map[string]string, error) {
			return map[string]string{"one": p.index(image+"/one", "", "", oci, "", both...), "two": p.single(image+"/two", "linux", "amd64")}, nil
		}, planned(product.Images, "", version, product.Target{Name: "app", Kind: "bake"}), record.Images, 0, 0},
		"Worker and image": {func(p *place, s *scanner) (map[string]string, error) {
			built := map[string]string{"worker": image + "/worker@" + p.manifest(image+"/worker", workerType, "code"),
				"box": p.index(image+"/box", "", "", oci, "", "linux/amd64")}
			return built, errors.Join(p.attest(record.Packages, "worker", built["worker"], "", s), p.attest(record.Docker, "box", built["box"], "", s))
		}, planned(product.Workers, "", version, product.Target{Name: "worker", Kind: "worker"}, product.Target{Name: "box", Kind: "image"}), record.Qualifier, 0, 2},
	} {
		p, s := start(t), &scanner{}
		built, err := test.build(p, s)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if s.files != test.files || s.images != test.images {
			t.Errorf("%s: scanned %d files and %d images", name, s.files, s.images)
		}
		if test.releaser != record.Images {
			if _, err := p.release(p.as(test.releaser, "2"), test.plan, built); err == nil {
				t.Errorf("%s: released with the evidence of another attempt", name)
			}
		}
		if got, err := p.release(p.as(test.releaser, "1"), test.plan, built); err != nil || got.Version != "v0.1.0" {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
	}
}

func TestAttestRefuses(t *testing.T) {
	const mise = "application/vnd.mise.tool.v1"
	worker := func(p *place) string { return image + "/one@" + p.manifest(image+"/one", workerType, "code") }
	for name, test := range map[string]struct {
		builder, artifact, version string
		image                      func(p *place) string
		scanner                    *scanner
	}{
		"another version":  {record.GoImage, "runtime", "v0.2.0", func(p *place) string { return p.index(image, "v0.1.0", "", oci, "", "linux/amd64", "linux/arm64") }, &scanner{}},
		"missing platform": {record.GoImage, "runtime", "v0.1.0", func(p *place) string { return p.index(image, "v0.1.0", "", oci, "", "linux/amd64") }, &scanner{}},
		"another place":    {record.GoImage, "runtime", "v0.1.0", func(p *place) string { return p.index(image+"/x", "v0.1.0", "", oci, "", "linux/amd64", "linux/arm64") }, &scanner{}},
		"image as an archive": {record.GoCLI, "cli", "v0.1.0", func(p *place) string {
			return p.index(image+"-cli", "v0.1.0", "", oci, "", "darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64")
		}, &scanner{}},
		"path as a file name": {record.GoCLI, "cli", "v0.1.0", func(p *place) string {
			return p.index(image+"-cli", "v0.1.0", mise, gzip, "../%s_%s.tar.gz", "darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64")
		}, &scanner{}},
		"failed scan":     {record.GoImage, "runtime", "v0.1.0", func(p *place) string { return p.index(image, "v0.1.0", "", oci, "", "linux/amd64", "linux/arm64") }, &scanner{err: errors.New("no syft")}},
		"not a builder":   {record.Finalizer, "runtime", "v0.1.0", func(p *place) string { return p.index(image, "v0.1.0", "", oci, "", "linux/amd64", "linux/arm64") }, &scanner{}},
		"empty inventory": {record.Packages, "one", "", worker, &scanner{text: `{"spdxVersion":"SPDX-2.3"}`}},
		"no inventory":    {record.Packages, "one", "", worker, &scanner{text: "x"}},
		"no artifact":     {record.GoImage, "runtime", "v0.1.0", func(*place) string { return image + "@" + godigest.FromString("x").String() }, &scanner{}},
	} {
		p := start(t)
		built := test.image(p)
		if err := p.attest(test.builder, test.artifact, built, test.version, test.scanner); err == nil {
			t.Errorf("%s: attested", name)
		}
		// What does not fit is not signed first and refused then.
		if p.signed(built) {
			t.Errorf("%s: signed", name)
		}
	}
}

// signed reports whether anything is attached to an artifact or to one of its platforms.
func (p *place) signed(image string) bool {
	repository, digest, _ := strings.Cut(image, "@")
	_, platforms, _ := p.store.Describe(p.t.Context(), repository, digest)
	digests := slices.Collect(maps.Values(platforms))
	for _, digest := range append(digests, digest) {
		if p.tag(repository, strings.Replace(digest, ":", "-", 1)) != "" {
			return true
		}
	}
	return false
}

// forgetful is a registry that says it has stored a signature, but has not.
type forgetful struct{ proof.Store }

func (forgetful) Attach(context.Context, string, string, string, []byte) error { return nil }

func TestALostSignatureIsNoticed(t *testing.T) {
	p := start(t)
	built := p.index(image, "v0.1.0", "", oci, "", "linux/amd64", "linux/arm64")
	issuer := p.issuer
	issuer.Registry = forgetful{p.store}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	p.as(record.GoImage, "1")
	if err := issuer.Attest(ctx, "runtime", built, "v0.1.0", (&scanner{}).scan); err == nil {
		t.Error("nothing was stored")
	}
}
