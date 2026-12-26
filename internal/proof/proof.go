// Package proof checks the evidence of a release: that the claimed workflow built every artifact from the claimed commit,
// in the claimed run, and that its tests passed.
//
// The record of a release only claims these facts. Each one has to be signed by a workflow of sphr2k/ci, for the exact
// digest. Every accepted statement of the run is checked, so conflicting evidence fails.
package proof

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sync"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sigstore/sigstore-go/pkg/root"
	"golang.org/x/sync/errgroup"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/internal/record"
)

const (
	issuer = "https://token.actions.githubusercontent.com"
	github = "https://github.com/"
	main   = "refs/heads/main"
	// parallel limits the subjects that are read at the same time.
	parallel = 8
)

// Checker reads evidence from the registry.
type Checker struct {
	Client evidence.Client
	// Trust is the root of GitHub's signing certificates.
	Trust root.TrustedMaterial
	// Approved fails unless a revision is on the protected main branch of sphr2k/ci. GitHub also finds commits of forks
	// there by their digest, so a certificate alone does not show that the signer was reviewed.
	Approved func(ctx context.Context, revision string) error
}

// subject is something that was signed: a manifest or a file.
type subject struct {
	image   *evidence.Image
	name    string
	bundles []*evidence.Bundle
}

// origin is what the certificate of a statement has to say.
type origin struct {
	repository, source string
	signer             record.Signer
}

func (o origin) invocation() string {
	return fmt.Sprintf("%s%s/actions/runs/%s/attempts/%s", github, o.repository, o.signer.Run.ID, o.signer.Run.Attempt)
}

// signers are the two names of a reusable workflow: called at main or at an exact commit. Both run the same revision.
func (o origin) signers() []string {
	return []string{github + o.signer.Workflow + "@" + main, github + o.signer.Workflow + "@" + o.signer.Revision}
}

// VerifyArtifacts checks every artifact of a release.
func (c Checker) VerifyArtifacts(ctx context.Context, release record.Release) error {
	return c.verify(ctx, release, slices.Sorted(maps.Keys(release.Artifacts)))
}

func (c Checker) verify(ctx context.Context, release record.Release, names []string) error {
	if err := release.Validate(); err != nil {
		return err
	}
	if err := c.approve(ctx, release); err != nil {
		return err
	}
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(parallel)
	for _, name := range names {
		artifact := release.Artifacts[name]
		check := check{c, release, artifact}
		for _, platform := range check.subjects() {
			group.Go(func() error {
				if err := check.verify(ctx, platform); err != nil {
					return fmt.Errorf("%s, %s: %w", name, platform, err)
				}
				return nil
			})
		}
	}
	return group.Wait()
}

func (c Checker) approve(ctx context.Context, release record.Release) error {
	revisions := map[string]bool{release.Signer.Revision: true}
	for _, artifact := range release.Artifacts {
		revisions[artifact.Signer.Revision] = true
	}
	for _, revision := range slices.Sorted(maps.Keys(revisions)) {
		if err := c.Approved(ctx, revision); err != nil {
			return fmt.Errorf("signer revision %.12s: %w", revision, err)
		}
	}
	return nil
}

// VerifyRecord checks that the signer in the release has signed its record.
func (c Checker) VerifyRecord(ctx context.Context, release record.Release, digest string) error {
	if err := c.Approved(ctx, release.Signer.Revision); err != nil {
		return fmt.Errorf("signer revision %.12s: %w", release.Signer.Revision, err)
	}
	from := origin{release.Repository, release.Source, release.Signer}
	s, err := c.open(ctx, record.Location(release.Repository), digest)
	if err != nil {
		return err
	}
	if release.Schema == record.Versioned {
		return c.provenance(ctx, s, from)
	}
	return c.tests(ctx, s, from, components(release))
}

// components are the tests that the qualifier signs for the record of a channel.
func components(release record.Release) []string {
	var tests []string
	for name := range release.Artifacts {
		tests = append(tests, "release-component-"+name)
	}
	return tests
}

func (c Checker) open(ctx context.Context, repository, digest string) (subject, error) {
	image, err := c.Client.Open(repository + "@" + digest)
	if err != nil {
		return subject{}, err
	}
	return attached(ctx, image, repository)
}

func attached(ctx context.Context, image *evidence.Image, name string) (subject, error) {
	bundles, err := image.Bundles(ctx)
	return subject{image, name, bundles}, err
}

// statements returns all predicates of one type that this origin has signed for the subject.
func (c Checker) statements(ctx context.Context, s subject, from origin, predicateType string) ([]evidence.Claims, error) {
	signer := evidence.Signer{Trust: c.Trust, Issuer: issuer, SourceRepository: from.repository, SourceRef: main,
		SubjectRegExp: "^(?:" + regexp.QuoteMeta(from.signers()[0]) + "|" + regexp.QuoteMeta(from.signers()[1]) + ")$",
		// GitHub signs with its own authority, which has timestamps instead of public logs.
		SignedTimestamps: true, SkipTransparencyLog: true, SkipCertificateTransparency: true}
	found, err := s.image.Attestations(ctx, s.bundles, signer, predicateType, from.invocation())
	if err != nil {
		return nil, err
	}
	for _, claims := range found {
		if err := checkClaims(claims, from, evidence.Subject{Name: s.name, SHA256: s.image.Signed().Encoded()}); err != nil {
			return nil, fmt.Errorf("%s: %w", predicateType, err)
		}
	}
	return found, nil
}

// checkClaims compares what every statement has: its certificate and its subject.
func checkClaims(claims evidence.Claims, from origin, want evidence.Subject) error {
	if !slices.Contains(from.signers(), claims.Signer) || claims.SignerDigest != from.signer.Revision || claims.RunInvocation != from.invocation() {
		return errors.New("signed by another workflow, revision or run")
	}
	if claims.SourceRepository != github+from.repository || claims.SourceRef != main || claims.SourceDigest != from.source {
		return errors.New("signed for another commit")
	}
	if claims.RunnerEnvironment != "github-hosted" {
		return errors.New("signed on a runner that GitHub does not host")
	}
	if !slices.Equal(claims.Subjects, []evidence.Subject{want}) {
		return errors.New("signed for another subject")
	}
	return nil
}

// Approve builds the check for Checker.Approved. It asks once for each revision.
func Approve(history interface {
	Main(ctx context.Context) (string, error)
	Ancestor(ctx context.Context, older, newer string) (bool, error)
}) func(context.Context, string) error {
	var lock sync.Mutex
	approved := map[string]bool{}
	return func(ctx context.Context, revision string) error {
		lock.Lock()
		defer lock.Unlock()
		if approved[revision] {
			return nil
		}
		tip, err := history.Main(ctx)
		if err != nil {
			return err
		}
		if tip != revision {
			ancestor, err := history.Ancestor(ctx, revision, tip)
			if err != nil {
				return err
			}
			if !ancestor {
				return errors.New("not on main of sphr2k/ci")
			}
		}
		approved[revision] = true
		return nil
	}
}

// manifest reads the manifest of the subject. The registry client compares it with the digest.
func (s subject) manifest(ctx context.Context) (ocispec.Manifest, error) {
	var result ocispec.Manifest
	raw, err := s.image.Manifest(ctx)
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(raw, &result)
	if err == nil && (result.SchemaVersion != 2 || result.MediaType != ocispec.MediaTypeImageManifest || len(result.Layers) == 0) {
		err = errors.New("unexpected manifest")
	}
	return result, err
}

func (s subject) index(ctx context.Context) (ocispec.Index, error) {
	var result ocispec.Index
	raw, err := s.image.Manifest(ctx)
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(raw, &result)
	if err == nil && (result.SchemaVersion != 2 || result.MediaType != ocispec.MediaTypeImageIndex) {
		err = errors.New("unexpected index")
	}
	return result, err
}

func (c Checker) file(ctx context.Context, repository, name string, file digest.Digest, size int64) (subject, error) {
	image, err := c.Client.OpenFile(ctx, repository, file, size)
	if err != nil {
		return subject{}, err
	}
	return attached(ctx, image, name)
}
