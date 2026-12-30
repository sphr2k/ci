package release

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/sphr2k/ci/internal/record"
)

// mainChannel follows the newest release of the Workers of a repository. Scheduled data has a channel of its own.
const mainChannel = "main"

// advance moves a channel to a qualified release and returns the digest of its record. The commit of a Worker release
// also gets a tag that never moves. Data is built again from the same commit, so it has none.
func (p Publisher) advance(ctx context.Context, digest, channel string) (record.Release, error) {
	data := channel != mainChannel
	if data && (!strings.HasSuffix(channel, "-main") || channel == "-main") {
		return record.Release{}, fmt.Errorf("invalid channel %q", channel)
	}
	location := record.Location(p.Repository)
	release, err := p.verified(ctx, digest)
	if err != nil {
		return release, err
	}
	current, err := p.Registry.Resolve(ctx, location, channel)
	if err != nil {
		return release, err
	}
	if current != "" && current != digest {
		previous, err := p.verified(ctx, current)
		if err != nil {
			return release, fmt.Errorf("current release of %s: %w", channel, err)
		}
		// Another release of the same commit is fine for data. For Workers the tag of the commit refuses it below.
		if previous.Source != release.Source {
			forward, err := p.GitHub.Ancestor(ctx, previous.Source, release.Source)
			if err != nil {
				return release, err
			}
			if !forward {
				return release, fmt.Errorf("%s already has a newer release", channel)
			}
		}
	}
	if err := p.requireTip(ctx, release.Source); err != nil {
		return release, err
	}
	if !data {
		if err := p.alias(ctx, location, digest, commitTag(release.Source)); err != nil {
			return release, err
		}
	}
	if current != digest {
		// The write is unconditional. This catches another writer, the concurrency group of the workflow excludes one.
		if again, err := p.Registry.Resolve(ctx, location, channel); err != nil || again != current {
			return release, errors.Join(err, fmt.Errorf("%s has changed during the release", channel))
		}
		if err := p.requireTip(ctx, release.Source); err != nil {
			return release, err
		}
		if err := p.Registry.Tag(ctx, location, digest, channel); err != nil {
			return release, err
		}
	}
	return release, p.Registry.Await(ctx, location, digest, channel)
}

func commitTag(commit string) string { return "sha-" + commit }

// verified reads a record of a channel by its digest and checks its signature.
func (p Publisher) verified(ctx context.Context, digest string) (record.Release, error) {
	data, err := p.Registry.PullRecord(ctx, record.Location(p.Repository), digest)
	if err != nil {
		return record.Release{}, err
	}
	release, err := record.Decode(data, p.Repository)
	if err != nil {
		return release, err
	}
	if release.Schema != record.Continuous {
		return release, errors.New("a channel holds only continuous releases")
	}
	if err := p.Evidence.VerifyRecord(ctx, release, digest); err != nil {
		return release, fmt.Errorf("signature of the release record: %w", err)
	}
	return release, nil
}

// name gives the promoted release of a commit its version. No second record is
// written. A reservation keeps its own commit, so a later run completes the version of the earlier one. The result is the
// released commit and the digest.
func (p Publisher) name(ctx context.Context, commit, version, notes string) (source, digest string, err error) {
	if err := validVersion(version); err != nil {
		return "", "", err
	}
	location := record.Location(p.Repository)
	reserved, err := p.GitHub.Find(ctx, version)
	if err != nil {
		return "", "", err
	}
	if reserved != nil {
		commit = reserved.Commit
	}
	digest, err = p.Registry.Resolve(ctx, location, commitTag(commit))
	if err != nil {
		return "", "", err
	}
	if digest == "" {
		return "", "", fmt.Errorf("no release was promoted for %.12s", commit)
	}
	release, err := p.verified(ctx, digest)
	if err != nil {
		return "", "", err
	}
	if release.Source != commit {
		return "", "", errors.New("the tag of the commit names the release of another one")
	}
	if err := p.requireAncestor(ctx, commit); err != nil {
		return "", "", err
	}
	// These fail on a conflict before anything is reserved.
	if _, err := p.tagged(ctx, location, digest, version); err != nil {
		return "", "", err
	}
	if found, err := p.GitHub.TagCommit(ctx, version); err != nil || found != "" && found != commit {
		return "", "", errors.Join(err, fmt.Errorf("the Git tag %s belongs to another commit", version))
	}
	if reserved == nil {
		body := fmt.Sprintf("%s\n\nQualified release record: `%s:%s@%s`", notes, location, version, digest)
		created, err := p.GitHub.CreateDraft(ctx, Reservation{Tag: version, Commit: commit, Body: body, Draft: true})
		if err != nil {
			return "", "", err
		}
		reserved = &created
	}
	if reserved.Draft {
		if err := p.gitTag(ctx, version, commit); err != nil {
			return "", "", err
		}
		if err := p.alias(ctx, location, digest, version); err != nil {
			return "", "", err
		}
		if err := p.GitHub.Publish(ctx, reserved.ID, reserved.Body, true); err != nil {
			return "", "", err
		}
	}
	published, err := p.GitHub.Release(ctx, reserved.ID)
	if err != nil {
		return "", "", err
	}
	if published.Draft || published.Prerelease || !published.Immutable || published.Tag != version || published.Commit != commit {
		return "", "", errors.New("GitHub does not show the expected immutable release")
	}
	// A missing tag is an error here: a published release has to have one already.
	if found, err := p.GitHub.TagCommit(ctx, version); err != nil || found != commit {
		return "", "", errors.Join(err, fmt.Errorf("the Git tag %s does not name the released commit", version))
	}
	return commit, digest, p.Registry.Await(ctx, location, digest, version)
}
