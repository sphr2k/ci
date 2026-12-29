package release

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/sphr2k/ci/internal/record"
)

// Component is one built artifact of a candidate.
type Component struct {
	// Builder is the workflow that built it, such as record.GoImage.
	Builder string
	// Image is its repository and digest, REPOSITORY@sha256:DIGEST.
	Image string
}

// Inspector reads what an artifact is.
type Inspector interface {
	// Describe returns the media type of an artifact, and its platforms if it is an index.
	Describe(ctx context.Context, repository, digest string) (mediaType string, platforms map[string]string, err error)
}

// Assemble adds the artifacts to a release. The builders run in the same run as the signer, from the same commit and at
// the same revision. The result only claims this: the evidence of each artifact has to prove it.
func Assemble(ctx context.Context, registry Inspector, release record.Release, components map[string]Component) (record.Release, error) {
	release.Artifacts = map[string]record.Artifact{}
	for name, component := range components {
		repository, digest, found := strings.Cut(component.Image, "@")
		if !found {
			return release, fmt.Errorf("%s: %q has no digest", name, component.Image)
		}
		mediaType, platforms, err := registry.Describe(ctx, repository, digest)
		if err != nil {
			return release, fmt.Errorf("%s: %w", name, err)
		}
		release.Artifacts[name] = record.Artifact{Repository: repository, Digest: digest, MediaType: mediaType, Platforms: platforms, Source: release.Source,
			Signer: record.Signer{Workflow: component.Builder, Revision: release.Signer.Revision, Run: release.Signer.Run}}
	}
	return release, release.Validate()
}

// qualify checks the artifacts of a channel release, stores its signed record and returns the digest. Nobody follows the
// record until advance.
func (p Publisher) qualify(ctx context.Context, candidate record.Release) (string, error) {
	if candidate.Schema != record.Continuous || candidate.Repository != p.Repository {
		return "", errors.New("only a candidate of this repository for a channel can be qualified")
	}
	data, err := candidate.Encode()
	if err != nil {
		return "", err
	}
	if err := p.Evidence.VerifyArtifacts(ctx, candidate); err != nil {
		return "", fmt.Errorf("evidence of the artifacts: %w", err)
	}
	if err := p.requireTip(ctx, candidate.Source); err != nil {
		return "", err
	}
	if err := p.stage(ctx, candidate, data); err != nil {
		return "", err
	}
	return record.Digest(data)
}

// promoted returns the record of a commit that a run has already promoted, or an empty string.
func (p Publisher) promoted(ctx context.Context, commit string) (string, error) {
	return p.Registry.Resolve(ctx, record.Location(p.Repository), commitTag(commit))
}
