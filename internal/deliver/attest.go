package deliver

import (
	"context"
	"strings"

	"github.com/sphr2k/ci/internal/attest"
	"github.com/sphr2k/ci/internal/proof"
	"github.com/sphr2k/ci/internal/record"
	"github.com/sphr2k/ci/internal/release"
)

// Attest signs the evidence of one artifact as the workflow that has built it. Image is REPOSITORY@DIGEST. Version is empty
// for an artifact of a channel.
func Attest(ctx context.Context, issuer proof.Issuer, registry release.Inspector, job attest.Job, name, image, version string, scan proof.Scanner) error {
	builder := signer(job)
	claim, err := record.Claim(job.Repository, job.Commit, version, builder)
	if err != nil {
		return err
	}
	claim, err = release.Assemble(ctx, registry, claim, map[string]release.Component{name: {Builder: builder.Workflow, Image: image}})
	if err != nil {
		return err
	}
	return issuer.SignArtifact(ctx, claim, name, scan)
}

// signer is the reusable workflow of the running job.
func signer(job attest.Job) record.Signer {
	workflow, _, _ := strings.Cut(job.JobWorkflow, "@")
	return record.Signer{Workflow: workflow, Revision: job.JobRevision, Run: record.Run{ID: job.Run, Attempt: job.Attempt}}
}
