// Package release releases what a plan has decided and the builders have built. It also completes an interrupted
// publication.
//
// A version is reserved by a draft release on GitHub, which holds the signed record. From then on the version belongs to
// that record: a later run only completes it, with the original artifacts and the original run in the record, also from a
// newer commit. Nothing is ever built again for it. Tags of a version never move. A channel moves forward only.
//
// GitHub Actions has to run one publication of a repository at a time. The registry cannot compare before it writes.
package release

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/sphr2k/ci/internal/record"
	"github.com/sphr2k/ci/internal/version"
)

// Registry is the access to published artifacts.
type Registry interface {
	record.Inspector
	// Resolve returns the digest behind a tag, or an empty string if there is no such tag. Any other failure is an error.
	Resolve(ctx context.Context, repository, tag string) (string, error)
	// Tag points a tag to a digest of the same repository.
	Tag(ctx context.Context, repository, digest, tag string) error
	// PushRecord stores record.Manifest of the data under a tag.
	PushRecord(ctx context.Context, repository, tag string, data []byte) error
	// PullRecord returns the data of a stored record, checked with record.Layer and record.Content.
	PullRecord(ctx context.Context, repository, digest string) ([]byte, error)
}

// GitHub is the access to the source repository.
type GitHub interface {
	// Main returns the tip of the protected main branch. It fails if main is not protected.
	Main(ctx context.Context) (string, error)
	// Ancestor reports whether older comes before newer.
	Ancestor(ctx context.Context, older, newer string) (bool, error)
	Release(ctx context.Context, id int64) (Reservation, error)
	// Find returns the release or draft of a tag, or nil. Several are an error.
	Find(ctx context.Context, tag string) (*Reservation, error)
	CreateDraft(ctx context.Context, draft Reservation) (Reservation, error)
	// Publish turns a draft into a release with this text. GitHub shows one release of a repository as the latest.
	Publish(ctx context.Context, id int64, body string, latest bool) error
	// TagCommit returns the commit of a Git tag, or an empty string.
	TagCommit(ctx context.Context, tag string) (string, error)
	CreateTag(ctx context.Context, tag, commit string) error
}

// Evidence checks and issues signatures.
type Evidence interface {
	// SignArtifacts vouches as the running job for artifacts that no job of a trusted workflow has built.
	SignArtifacts(ctx context.Context, release record.Release) error
	// VerifyArtifacts checks the complete evidence of every artifact against the claims of the release.
	VerifyArtifacts(ctx context.Context, release record.Release) error
	// VerifyRecord checks that the signer in the release has signed its record.
	VerifyRecord(ctx context.Context, release record.Release, digest string) error
	// SignRecord signs as the running job.
	SignRecord(ctx context.Context, release record.Release, digest string) error
}

// Reservation is a GitHub release. As a draft it reserves the version.
type Reservation struct {
	ID               int64
	Tag, Commit      string
	Body             string
	Draft, Immutable bool
	Prerelease       bool
	Assets           int
}

// Publisher releases one source repository as the running job.
type Publisher struct {
	Repository string
	// Commit and Signer are those of the running job.
	Commit   string
	Signer   record.Signer
	Registry Registry
	GitHub   GitHub
	Evidence Evidence
}

const (
	markerStart = "<!-- coordinated-release-v1:"
	markerEnd   = " -->"
)

var marker = regexp.MustCompile(`(?m)^<!-- coordinated-release-v1:([a-zA-Z0-9+/=]+) -->$`)

// ErrStale means that main has moved on. The next run plans again.
var ErrStale = errors.New("main has moved on")

// publish reserves and publishes a new version.
func (p Publisher) publish(ctx context.Context, candidate record.Release, notes string) error {
	if candidate.Schema != record.Versioned || candidate.Repository != p.Repository {
		return errors.New("only a candidate of this repository with a version can be published")
	}
	data, err := candidate.Encode()
	if err != nil {
		return err
	}
	// Nothing is signed or written before these checks have passed.
	if err := p.checkTags(ctx, candidate); err != nil {
		return err
	}
	if found, err := p.GitHub.Find(ctx, candidate.Tag()); err != nil || found != nil {
		return errors.Join(err, exists(found, candidate.Tag()))
	}
	if err := p.requireTip(ctx, candidate.Source); err != nil {
		return err
	}
	if candidate.Signer.Workflow == record.Images {
		// The images were built on a runner of the caller. This workflow vouches for them, on one of GitHub.
		if err := p.Evidence.SignArtifacts(ctx, candidate); err != nil {
			return fmt.Errorf("signing the artifacts: %w", err)
		}
	}
	if err := p.Evidence.VerifyArtifacts(ctx, candidate); err != nil {
		return fmt.Errorf("evidence of the artifacts: %w", err)
	}
	// The record is signed before the reservation, because only this run can sign it.
	if err := p.stage(ctx, candidate, data); err != nil {
		return err
	}
	if err := p.requireTip(ctx, candidate.Source); err != nil {
		return err
	}
	body := fmt.Sprintf("%s\n\nVerified artifacts and source identity are recorded in `%s:%s`.\n\n%s%s%s",
		strings.ReplaceAll(notes, markerStart, ""), record.Location(p.Repository), candidate.RegistryTag(),
		markerStart, base64.StdEncoding.EncodeToString(data), markerEnd)
	draft, err := p.GitHub.CreateDraft(ctx, Reservation{Tag: candidate.Tag(), Commit: candidate.Source, Body: body, Draft: true})
	if err != nil {
		return err
	}
	return p.complete(ctx, draft, candidate, data)
}

func exists(found *Reservation, tag string) error {
	if found == nil {
		return nil
	}
	return fmt.Errorf("%s is already reserved or released", tag)
}

// resume completes a reserved version. It reads everything from the reservation, so the running commit does not matter.
func (p Publisher) resume(ctx context.Context, id int64) (record.Release, error) {
	reserved, err := p.GitHub.Release(ctx, id)
	if err != nil {
		return record.Release{}, err
	}
	data, err := p.reservedRecord(ctx, reserved)
	if err != nil {
		return record.Release{}, err
	}
	release, err := record.Decode(data, p.Repository)
	if err != nil {
		return release, err
	}
	if release.Schema != record.Versioned || release.Tag() != reserved.Tag || release.Source != reserved.Commit || reserved.Prerelease {
		return release, errors.New("the reservation and its record name different releases")
	}
	digest, err := record.Digest(data)
	if err != nil {
		return release, err
	}
	// A draft can be edited. Only the signature shows that the finalizer has written this record.
	if err := p.Evidence.VerifyRecord(ctx, release, digest); err != nil {
		return release, fmt.Errorf("signature of the reserved record: %w", err)
	}
	if err := p.checkTags(ctx, release); err != nil {
		return release, err
	}
	if err := p.Evidence.VerifyArtifacts(ctx, release); err != nil {
		return release, fmt.Errorf("evidence of the artifacts: %w", err)
	}
	return release, p.complete(ctx, reserved, release, data)
}

func (p Publisher) reservedRecord(ctx context.Context, reserved Reservation) ([]byte, error) {
	if match := marker.FindStringSubmatch(reserved.Body); match != nil {
		return base64.StdEncoding.DecodeString(match[1])
	}
	if reserved.Draft {
		return nil, errors.New("the draft holds no release record")
	}
	// It was interrupted after the publication. The record is in the registry then.
	location := record.Location(p.Repository)
	digest, err := p.Registry.Resolve(ctx, location, strings.ReplaceAll(reserved.Tag, "/", "-"))
	if err != nil {
		return nil, err
	}
	if digest == "" {
		return nil, errors.New("the published release has no record")
	}
	return p.Registry.PullRecord(ctx, location, digest)
}

// complete performs the steps after the reservation. Each one is skipped if an earlier run has done it.
func (p Publisher) complete(ctx context.Context, reserved Reservation, release record.Release, data []byte) error {
	if reserved.Tag != release.Tag() || reserved.Commit != release.Source {
		return errors.New("GitHub has reserved another release")
	}
	if reserved.Draft {
		if err := p.requireAncestor(ctx, release.Source); err != nil {
			return err
		}
		if err := p.gitTag(ctx, release.Tag(), release.Source); err != nil {
			return err
		}
		for _, name := range slices.Sorted(maps.Keys(release.Artifacts)) {
			artifact := release.Artifacts[name]
			if err := p.alias(ctx, artifact.Repository, artifact.Digest, artifactTag(artifact, release.Version)); err != nil {
				return err
			}
		}
		digest, err := record.Digest(data)
		if err != nil {
			return err
		}
		if err := p.alias(ctx, record.Location(p.Repository), digest, release.RegistryTag()); err != nil {
			return err
		}
		body, _, _ := strings.Cut(reserved.Body, markerStart)
		// A repository can have several Go products, so none of their releases is the latest.
		latest := release.Signer.Workflow == record.Images
		if err := p.GitHub.Publish(ctx, reserved.ID, strings.TrimSpace(body), latest); err != nil {
			return err
		}
	}
	return p.confirm(ctx, reserved.ID, release, data)
}

// confirm reads the published release back. Consumers find it only now.
func (p Publisher) confirm(ctx context.Context, id int64, release record.Release, data []byte) error {
	published, err := p.GitHub.Release(ctx, id)
	if err != nil {
		return err
	}
	// Releases of a private image repository are mutable. Their signed record holds the digests.
	if published.Draft || published.Prerelease || !published.Immutable && release.Signer.Workflow != record.Images ||
		published.Tag != release.Tag() || published.Commit != release.Source || published.Assets != 0 {
		return errors.New("GitHub does not show the expected immutable release without assets")
	}
	if commit, err := p.GitHub.TagCommit(ctx, release.Tag()); err != nil || commit != release.Source {
		return errors.Join(err, fmt.Errorf("the Git tag %s does not name the released commit", release.Tag()))
	}
	for _, name := range slices.Sorted(maps.Keys(release.Artifacts)) {
		artifact := release.Artifacts[name]
		if err := p.requireTag(ctx, artifact.Repository, artifact.Digest, artifactTag(artifact, release.Version)); err != nil {
			return err
		}
	}
	location := record.Location(p.Repository)
	digest, err := record.Digest(data)
	if err != nil {
		return err
	}
	if err := p.requireTag(ctx, location, digest, release.RegistryTag()); err != nil {
		return err
	}
	if _, err := p.Registry.PullRecord(ctx, location, digest); err != nil {
		return err
	}
	return p.Evidence.VerifyRecord(ctx, release, digest)
}

// stage stores and signs a record under a tag that nobody follows.
func (p Publisher) stage(ctx context.Context, release record.Release, data []byte) error {
	location := record.Location(p.Repository)
	digest, err := record.Digest(data)
	if err != nil {
		return err
	}
	tag := "record-" + strings.TrimPrefix(digest, "sha256:")
	found, err := p.Registry.Resolve(ctx, location, tag)
	if err != nil {
		return err
	}
	if found == "" {
		if err := p.Registry.PushRecord(ctx, location, tag, data); err != nil {
			return err
		}
	}
	if err := p.requireTag(ctx, location, digest, tag); err != nil {
		return err
	}
	if p.Evidence.VerifyRecord(ctx, release, digest) == nil {
		return nil
	}
	if err := p.Evidence.SignRecord(ctx, release, digest); err != nil {
		return fmt.Errorf("signing the release record: %w", err)
	}
	return p.Evidence.VerifyRecord(ctx, release, digest)
}

// artifactTag is the version. OpenTofu reads the versions of a provider from its tags and accepts no leading v.
func artifactTag(artifact record.Artifact, version string) string {
	if artifact.Signer.Workflow == record.Provider {
		return strings.TrimPrefix(version, "v")
	}
	return version
}

// checkTags fails if a tag of the version already belongs to something else.
func (p Publisher) checkTags(ctx context.Context, release record.Release) error {
	for _, name := range slices.Sorted(maps.Keys(release.Artifacts)) {
		artifact := release.Artifacts[name]
		if _, err := p.tagged(ctx, artifact.Repository, artifact.Digest, artifactTag(artifact, release.Version)); err != nil {
			return err
		}
	}
	commit, err := p.GitHub.TagCommit(ctx, release.Tag())
	if err == nil && commit != "" && commit != release.Source {
		err = fmt.Errorf("the Git tag %s belongs to another commit", release.Tag())
	}
	return err
}

// tagged reports whether a tag that never moves is already set. It fails if it belongs to another digest.
func (p Publisher) tagged(ctx context.Context, repository, digest, tag string) (bool, error) {
	found, err := p.Registry.Resolve(ctx, repository, tag)
	if err != nil {
		return false, fmt.Errorf("%s:%s: %w", repository, tag, err)
	}
	if found != "" && found != digest {
		return false, fmt.Errorf("%s:%s belongs to another digest", repository, tag)
	}
	return found != "", nil
}

func (p Publisher) alias(ctx context.Context, repository, digest, tag string) error {
	set, err := p.tagged(ctx, repository, digest, tag)
	if err != nil {
		return err
	}
	if !set {
		if err := p.Registry.Tag(ctx, repository, digest, tag); err != nil {
			return err
		}
	}
	return p.requireTag(ctx, repository, digest, tag)
}

func (p Publisher) requireTag(ctx context.Context, repository, digest, tag string) error {
	set, err := p.tagged(ctx, repository, digest, tag)
	if err == nil && !set {
		err = fmt.Errorf("%s:%s is missing", repository, tag)
	}
	return err
}

func (p Publisher) gitTag(ctx context.Context, tag, commit string) error {
	found, err := p.GitHub.TagCommit(ctx, tag)
	if err != nil {
		return err
	}
	if found == "" {
		// GitHub can miss the new tag in a read right after this. It is read back once the release is published.
		return p.GitHub.CreateTag(ctx, tag, commit)
	}
	if found != commit {
		return fmt.Errorf("the Git tag %s belongs to another commit", tag)
	}
	return nil
}

func (p Publisher) requireTip(ctx context.Context, commit string) error {
	tip, err := p.GitHub.Main(ctx)
	if err != nil {
		return fmt.Errorf("the tip of main is unknown: %w", err)
	}
	if tip != commit {
		return fmt.Errorf("%.12s is not its newest commit: %w", commit, ErrStale)
	}
	return nil
}

func (p Publisher) requireAncestor(ctx context.Context, commit string) error {
	tip, err := p.GitHub.Main(ctx)
	if err != nil {
		return fmt.Errorf("the tip of main is unknown: %w", err)
	}
	if tip == commit {
		return nil
	}
	ancestor, err := p.GitHub.Ancestor(ctx, commit, tip)
	if err == nil && !ancestor {
		err = fmt.Errorf("%.12s is not in the history of main", commit)
	}
	return err
}

func validVersion(value string) error {
	if !version.Stable(value) {
		return fmt.Errorf("invalid version %q", value)
	}
	return nil
}
