package release

import (
	"context"
	"errors"
	"fmt"

	"github.com/sphr2k/ci/internal/record"
)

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
