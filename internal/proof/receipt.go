package proof

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	godigest "github.com/opencontainers/go-digest"

	"github.com/sphr2k/ci/internal/attest"
	"github.com/sphr2k/ci/internal/record"
)

const (
	moduleCheck = "sphr2k/ci/.github/workflows/go-module-proof.yml"
	receiptName = "go-source-check.txt"
)

// Several artifacts of one Go module share its check. The workflow of the check signs a receipt, and the workflows that
// build the artifacts ask for it: they state themselves that the check has passed, and anybody could call them without it.

// Receipt names the check of one module in one run attempt.
func Receipt(job attest.Job, directory string) (string, error) {
	if directory == "" || !filepath.IsLocal(directory) || path.Clean(directory) != directory || strings.ContainsAny(directory, ":\n\\") {
		return "", fmt.Errorf("invalid module directory %q", directory)
	}
	return strings.Join([]string{job.Run, job.Attempt, job.Commit, directory}, ":"), nil
}

func receiptOrigin(job attest.Job) origin {
	return origin{job.Repository, job.Commit, record.Signer{Workflow: moduleCheck, Revision: job.JobRevision, Run: record.Run{ID: job.Run, Attempt: job.Attempt}}}
}

// SignReceipt states that this run has checked the module.
func (i Issuer) SignReceipt(ctx context.Context, job attest.Job, directory string) error {
	text, err := Receipt(job, directory)
	if err != nil {
		return err
	}
	from := receiptOrigin(job)
	if err := i.ours(ctx, from); err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "receipt-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	file := filepath.Join(work, receiptName)
	if err := os.WriteFile(file, []byte(text+"\n"), 0o600); err != nil {
		return err
	}
	if err := i.signFile(ctx, job.Repository, file, godigest.FromString(text+"\n").String()); err != nil {
		return err
	}
	return i.readBack(ctx, func() error { return i.VerifyReceipt(ctx, job, directory) })
}

// VerifyReceipt fails unless the check of the module has passed in this run attempt.
func (c Checker) VerifyReceipt(ctx context.Context, job attest.Job, directory string) error {
	text, err := Receipt(job, directory)
	if err != nil {
		return err
	}
	if err := c.Approved(ctx, job.JobRevision); err != nil {
		return err
	}
	signed, err := c.file(ctx, fileEvidence(job.Repository), receiptName, godigest.FromString(text+"\n"), int64(len(text)+1))
	if err == nil {
		err = c.provenance(ctx, signed, receiptOrigin(job))
	}
	if err != nil {
		return errors.Join(errors.New("the module was not checked in this attempt. Evidence belongs to one attempt: use \"Re-run all jobs\""), err)
	}
	return nil
}
