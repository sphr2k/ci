package main

import (
	"context"
	"flag"
	"io"
	"os"

	"github.com/google/go-github/v94/github"
	"oras.land/oras-go/v2/registry/remote/credentials"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/internal/attest"
	"github.com/sphr2k/ci/internal/deliver"
	"github.com/sphr2k/ci/internal/forge"
	"github.com/sphr2k/ci/internal/hub"
	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/proof"
	"github.com/sphr2k/ci/internal/registry"
	"github.com/sphr2k/ci/internal/release"
)

// runRelease needs GH_TOKEN with contents: write, a docker login that may write packages, and id-token: write.
func runRelease(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("release", flag.ContinueOnError)
	flags.SetOutput(stderr)
	planFile := flags.String("plan", "", "output of cictl plan")
	name := flags.String("product", "", "name of the product in the plan. The only product of a repository has none")
	artifactsFile := flags.String("artifacts", "", "JSON object of artifact names and REPOSITORY@DIGEST. Completing a release needs none")
	if err := flags.Parse(args); err != nil {
		return err
	}
	var planned plan.Plan
	if err := read(*planFile, &planned); err != nil {
		return err
	}
	var artifacts map[string]string
	if *artifactsFile != "" {
		if err := read(*artifactsFile, &artifacts); err != nil {
			return err
		}
	}
	signer := attest.Signer{Token: forge.FromActions(getenv, stderr).Identity}
	job, err := signer.Job(ctx)
	if err != nil {
		return err
	}
	api, err := github.NewClient(github.WithAuthToken(getenv("GH_TOKEN")))
	if err != nil {
		return err
	}
	source, err := hub.New(api, job.Repository)
	if err != nil {
		return err
	}
	shared, err := hub.New(api, "sphr2k/ci")
	if err != nil {
		return err
	}
	store, err := registry.New()
	if err != nil {
		return err
	}
	login, err := credentials.NewStoreFromDocker(credentials.StoreOptions{})
	if err != nil {
		return err
	}
	cache, err := os.MkdirTemp("", "cictl-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(cache)
	client := evidence.Client{Cache: cache, Credentials: credentials.Credential(login)}
	trust, err := client.Trust(ctx, evidence.GitHub)
	if err != nil {
		return err
	}
	publisher := release.Publisher{Repository: job.Repository, Registry: store, GitHub: source,
		Evidence: proof.NewIssuer(proof.Checker{Client: client, Trust: trust, Approved: proof.Approve(shared)}, signer, store)}
	result, err := deliver.Release(ctx, publisher, store, job, planned, *name, artifacts)
	if err != nil {
		return err
	}
	return write(stdout, result)
}
