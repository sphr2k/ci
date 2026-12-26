package proof

import (
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/sphr2k/ci/internal/record"
)

func TestIndex(t *testing.T) {
	amd64, arm64 := digest.FromString("amd64"), digest.FromString("arm64")
	entry := func(id digest.Digest, architecture string) ocispec.Descriptor {
		return ocispec.Descriptor{Digest: id, Platform: &ocispec.Platform{OS: "linux", Architecture: architecture}}
	}
	c := check{release: record.Release{Schema: record.Versioned, Version: "v1.0.0", Source: "a"}, artifact: record.Artifact{
		Platforms: map[string]string{"linux/amd64": amd64.String(), "linux/arm64": arm64.String()}, Signer: record.Signer{Workflow: record.GoImage}}}
	index := func(version, source string, entries ...ocispec.Descriptor) ocispec.Index {
		return ocispec.Index{Manifests: entries, Annotations: map[string]string{ocispec.AnnotationVersion: version, ocispec.AnnotationRevision: source}}
	}
	if err := c.checkIndex(index("v1.0.0", "a", entry(amd64, "amd64"), entry(arm64, "arm64"))); err != nil {
		t.Error(err)
	}
	for name, other := range map[string]ocispec.Index{
		"digest":      index("v1.0.0", "a", entry(arm64, "amd64"), entry(amd64, "arm64")),
		"missing":     index("v1.0.0", "a", entry(amd64, "amd64")),
		"additional":  index("v1.0.0", "a", entry(amd64, "amd64"), entry(arm64, "arm64"), entry(arm64, "riscv64")),
		"twice":       index("v1.0.0", "a", entry(amd64, "amd64"), entry(arm64, "arm64"), entry(arm64, "arm64")),
		"no platform": index("v1.0.0", "a", entry(amd64, "amd64"), entry(arm64, "arm64"), ocispec.Descriptor{Digest: amd64}),
		"version":     index("v1.0.1", "a", entry(amd64, "amd64"), entry(arm64, "arm64")),
		"commit":      index("v1.0.0", "b", entry(amd64, "amd64"), entry(arm64, "arm64")),
	} {
		if c.checkIndex(other) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A Bake file decides about the annotations itself.
	c.artifact.Signer.Workflow = record.Images
	if err := c.checkIndex(index("", "", entry(amd64, "amd64"), entry(arm64, "arm64"))); err != nil {
		t.Error(err)
	}
}

func TestManifest(t *testing.T) {
	manifest := func(artifactType, layerType, title string, size int64) ocispec.Manifest {
		return ocispec.Manifest{ArtifactType: artifactType, Layers: []ocispec.Descriptor{{MediaType: layerType, Size: size, Annotations: map[string]string{ocispec.AnnotationTitle: title}}}}
	}
	const mise, gzip = "application/vnd.mise.tool.v1", "application/gzip"
	two := manifest(mise, gzip, "a.tar.gz", 1)
	two.Layers = append(two.Layers, two.Layers[0])
	for name, test := range map[string]struct {
		builder  string
		manifest ocispec.Manifest
		want     bool
	}{
		"CLI":                 {record.GoCLI, manifest(mise, gzip, "a.tar.gz", 1), true},
		"provider":            {record.Provider, manifest("application/vnd.opentofu.provider-target", "archive/zip", "a.zip", 1), true},
		"provider as CLI":     {record.GoCLI, manifest("application/vnd.opentofu.provider-target", "archive/zip", "a.zip", 1), false},
		"another type":        {record.GoCLI, manifest("application/x", gzip, "a.tar.gz", 1), false},
		"another layer":       {record.GoCLI, manifest(mise, "application/x", "a.tar.gz", 1), false},
		"two files":           {record.GoCLI, two, false},
		"path as name":        {record.GoCLI, manifest(mise, gzip, "../a.tar.gz", 1), false},
		"another suffix":      {record.GoCLI, manifest(mise, gzip, "a.zip", 1), false},
		"empty file":          {record.GoCLI, manifest(mise, gzip, "a.tar.gz", 0), false},
		"large file":          {record.GoCLI, manifest(mise, gzip, "a.tar.gz", archiveLimit+1), false},
		"Worker":              {record.Packages, manifest("application/vnd.mcp-gateway.worker-build-output.v1", "", "", 1), true},
		"data":                {record.Packages, manifest("application/vnd.sphr2k.data.v1", "", "", 1), true},
		"image as package":    {record.Packages, manifest("", "", "", 1), false},
		"image":               {record.GoImage, manifest("", "", "", 1), true},
		"package as an image": {record.Docker, manifest("application/vnd.sphr2k.data.v1", "", "", 1), false},
	} {
		c := check{artifact: record.Artifact{Signer: record.Signer{Workflow: test.builder}}}
		if err := c.checkManifest(test.manifest); (err == nil) != test.want {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The file of a CLI has evidence of its own.
func TestTheFileIsSignedByTheSameRun(t *testing.T) {
	_, c := published(t)
	release, _ := load(t, "platform-v0.13.0", "sphr2k/platform")
	artifact := release.Artifacts["cli"]
	s, err := c.open(t.Context(), artifact.Repository, artifact.Platforms["linux/amd64"])
	if err != nil {
		t.Fatal(err)
	}
	from := origin{release.Repository, artifact.Source, artifact.Signer}
	if err := (check{c, release, artifact}).content(t.Context(), s, from); err != nil {
		t.Error(err)
	}
	from.signer.Run.Attempt = "7"
	if err := (check{c, release, artifact}).content(t.Context(), s, from); err == nil {
		t.Error("accepted a file of another run")
	}
}
