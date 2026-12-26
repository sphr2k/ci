package proof

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/internal/attest"
	"github.com/sphr2k/ci/internal/record"
)

// Issuer signs as the running job, and checks what it has signed like any other reader. It is the release.Evidence of a
// publication.
type Issuer struct {
	Checker
	Signer   attest.Signer
	Registry interface {
		Attach(ctx context.Context, repository, digest, predicateType string, bundle []byte) error
	}
	// wait has the pauses before the evidence is read back. GHCR can take a moment to show it.
	wait []time.Duration
}

// NewIssuer returns the issuer of a job.
func NewIssuer(checker Checker, signer attest.Signer, registry interface {
	Attach(ctx context.Context, repository, digest, predicateType string, bundle []byte) error
}) Issuer {
	return Issuer{checker, signer, registry, []time.Duration{0, 3 * time.Second, 10 * time.Second}}
}

// SignRecord signs the record of a release that this job has qualified.
func (i Issuer) SignRecord(ctx context.Context, release record.Release, digest string) error {
	from := origin{release.Repository, release.Source, release.Signer}
	if err := i.ours(ctx, from); err != nil {
		return err
	}
	predicateType, predicate := provenance, any(nil)
	if release.Schema == record.Continuous {
		predicateType, predicate = testResult, passed(from, components(release))
	}
	repository := record.Location(release.Repository)
	bundle, err := i.Signer.Sign(ctx, evidence.Subject{Name: repository, SHA256: strings.TrimPrefix(digest, "sha256:")}, predicateType, predicate)
	if err != nil {
		return err
	}
	if err := i.Registry.Attach(ctx, repository, digest, predicateType, bundle); err != nil {
		return fmt.Errorf("storing the signature: %w", err)
	}
	for _, wait := range i.wait {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		if err = i.VerifyRecord(ctx, release, digest); err == nil {
			return nil
		}
	}
	return fmt.Errorf("reading the signature back: %w", err)
}

// ours refuses to sign for another run, before anything is stored that cannot be removed.
func (i Issuer) ours(ctx context.Context, from origin) error {
	job, err := i.Signer.Job(ctx)
	if err != nil {
		return err
	}
	workflow, _, _ := strings.Cut(job.JobWorkflow, "@")
	if job.Repository != from.repository || job.Ref != main || job.Commit != from.source || job.Invocation() != from.invocation() ||
		workflow != from.signer.Workflow || job.JobRevision != from.signer.Revision || job.Runner != "github-hosted" {
		return errors.New("the release names another run, commit or workflow than this job")
	}
	return nil
}
