package proof

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/sphr2k/ci/internal/record"
)

// whole stands for the artifact itself, next to its platforms.
const whole = "index"

const archiveLimit = 128 << 20

var fileName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

// archive is an artifact type whose platforms hold one file each.
type archive struct{ artifactType, layerType, suffix string }

var archives = map[string]archive{
	record.GoCLI:    {"application/vnd.mise.tool.v1", "application/gzip", ".tar.gz"},
	record.Provider: {"application/vnd.opentofu.provider-target", "archive/zip", ".zip"},
}

// packages are the artifact types of a Worker and of scheduled data.
var packages = []string{"application/vnd.mcp-gateway.worker-build-output.v1", "application/vnd.sphr2k.data.v1"}

// check covers one artifact of a release.
type check struct {
	Checker
	release  record.Release
	artifact record.Artifact
}

// subjects are the artifact itself and the platforms that have evidence of their own.
func (c check) subjects() []string {
	result := []string{whole}
	for _, platform := range slices.Sorted(maps.Keys(c.artifact.Platforms)) {
		// An image without an index is its own only platform. Everything else has to be an index, which is checked as such.
		if c.artifact.MediaType == ocispec.MediaTypeImageManifest && c.artifact.Platforms[platform] == c.artifact.Digest {
			return []string{platform}
		}
		result = append(result, platform)
	}
	// Bake pushes all platforms of an image at once, and signs only their index.
	if c.artifact.Signer.Workflow == record.Images {
		return result[:1]
	}
	return result
}

func (c check) verify(ctx context.Context, platform string) error {
	digest := c.artifact.Digest
	if platform != whole {
		digest = c.artifact.Platforms[platform]
	}
	s, err := c.open(ctx, c.artifact.Repository, digest)
	if err != nil {
		return err
	}
	from := origin{c.release.Repository, c.artifact.Source, c.artifact.Signer}
	if err := c.provenance(ctx, s, from); err != nil {
		return err
	}
	if len(c.artifact.Platforms) > 0 && platform == whole {
		if err := c.platforms(ctx, s); err != nil {
			return err
		}
	} else if err := c.content(ctx, s, from); err != nil {
		return err
	}
	tests := c.expected(platform)
	if tests == nil {
		return nil
	}
	if err := c.tests(ctx, s, from, tests); err != nil {
		return err
	}
	document, err := c.inventory(ctx, s, from)
	if err != nil {
		return err
	}
	if platform == whole && len(c.artifact.Platforms) > 0 {
		return document.lists(c.artifact.Platforms)
	}
	return document.namesPackage()
}

// expected names the tests of a subject. It is nil if the provenance is its only evidence.
func (c check) expected(platform string) []string {
	builder := c.artifact.Signer.Workflow
	start := func(platform string) string {
		// Files for Linux are started, those for macOS only validated. Its runners are too scarce to gate a release.
		if _, file := archives[builder]; file && !strings.HasPrefix(platform, "linux/") {
			return "archive-validation-" + strings.ReplaceAll(platform, "/", "-")
		}
		return "smoke-" + strings.ReplaceAll(platform, "/", "-")
	}
	switch {
	case builder == record.Packages:
		return []string{"oci-package-build"}
	case builder == record.Images:
		return nil
	case platform != whole:
		return []string{start(platform)}
	case builder == record.Docker:
		return nil
	}
	// The product's own check, and for a provider the check of what was built.
	tests := []string{"check"}
	if builder == record.Provider {
		tests = append(tests, "provider-check")
	}
	for platform := range c.artifact.Platforms {
		tests = append(tests, start(platform))
	}
	return tests
}

// platforms compares the index with the record.
func (c check) platforms(ctx context.Context, s subject) error {
	index, err := s.index(ctx)
	if err != nil {
		return err
	}
	return c.checkIndex(index)
}

func (c check) checkIndex(index ocispec.Index) error {
	found := map[string]string{}
	for _, entry := range index.Manifests {
		if entry.Platform == nil {
			return errors.New("the index has an entry without a platform")
		}
		found[entry.Platform.OS+"/"+entry.Platform.Architecture] = entry.Digest.String()
	}
	if len(index.Manifests) != len(found) || !maps.Equal(found, c.artifact.Platforms) {
		return errors.New("the index has other platforms than the record")
	}
	if builder := c.artifact.Signer.Workflow; c.release.Schema == record.Versioned && builder != record.Images &&
		(index.Annotations[ocispec.AnnotationVersion] != c.release.Version || index.Annotations[ocispec.AnnotationRevision] != c.release.Source) {
		return errors.New("the index names another version or commit")
	}
	return nil
}

// content checks the kind of a manifest. A file of a CLI is signed as well, because mise verifies the file it downloads.
func (c check) content(ctx context.Context, s subject, from origin) error {
	manifest, err := s.manifest(ctx)
	if err != nil {
		return err
	}
	if err := c.checkManifest(manifest); err != nil || c.artifact.Signer.Workflow != record.GoCLI {
		return err
	}
	layer := manifest.Layers[0]
	name := layer.Annotations[ocispec.AnnotationTitle]
	signed, err := c.file(ctx, fileEvidence(c.release.Repository), name, layer.Digest, layer.Size)
	if err == nil {
		err = c.provenance(ctx, signed, from)
	}
	if err != nil {
		return fmt.Errorf("evidence of %s: %w", name, err)
	}
	return nil
}

// fileEvidence is the registry repository with the evidence of files.
func fileEvidence(repository string) string {
	return "ghcr.io/" + strings.ToLower(repository) + "-evidence"
}

func (c check) checkManifest(manifest ocispec.Manifest) error {
	builder := c.artifact.Signer.Workflow
	want, file := archives[builder]
	if !file {
		if builder == record.Packages && !slices.Contains(packages, manifest.ArtifactType) || builder != record.Packages && manifest.ArtifactType != "" {
			return fmt.Errorf("unexpected artifact type %q", manifest.ArtifactType)
		}
		return nil
	}
	layer := manifest.Layers[0]
	name := layer.Annotations[ocispec.AnnotationTitle]
	if manifest.ArtifactType != want.artifactType || len(manifest.Layers) != 1 || layer.MediaType != want.layerType ||
		layer.Size <= 0 || layer.Size > archiveLimit || !fileName.MatchString(name) || !strings.HasSuffix(name, want.suffix) {
		return errors.New("expected a manifest with one archive")
	}
	return nil
}
