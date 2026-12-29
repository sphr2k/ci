package record

import (
	"context"
	"fmt"
	"strings"
)

// Component is one built artifact of a candidate.
type Component struct {
	// Builder is the workflow that built it, such as GoImage.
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
func Assemble(ctx context.Context, registry Inspector, release Release, components map[string]Component) (Release, error) {
	release.Artifacts = map[string]Artifact{}
	for name, component := range components {
		repository, digest, found := strings.Cut(component.Image, "@")
		if !found {
			return release, fmt.Errorf("%s: %q has no digest", name, component.Image)
		}
		mediaType, platforms, err := registry.Describe(ctx, repository, digest)
		if err != nil {
			return release, fmt.Errorf("%s: %w", name, err)
		}
		release.Artifacts[name] = Artifact{Repository: repository, Digest: digest, MediaType: mediaType, Platforms: platforms, Source: release.Source,
			Signer: Signer{Workflow: component.Builder, Revision: release.Signer.Revision, Run: release.Signer.Run}}
	}
	return release, release.Validate()
}
