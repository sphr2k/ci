package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"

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
	job, err := connect(ctx, getenv, stderr)
	if err != nil {
		return err
	}
	defer job.close()
	source, err := hub.New(job.github, job.Repository)
	if err != nil {
		return err
	}
	result, err := deliver.Release(ctx, deliver.Place{Registry: job.registry, GitHub: source, Issuer: job.issuer}, job.Job, planned, *name, artifacts)
	if err != nil {
		return err
	}
	return write(stdout, result)
}

// runAttest needs a docker login that may write packages, id-token: write, GH_TOKEN to read sphr2k/ci, and syft.
func runAttest(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) error {
	flags := flag.NewFlagSet("attest", flag.ContinueOnError)
	flags.SetOutput(stderr)
	name := flags.String("name", "", "name of the artifact in the release")
	image := flags.String("image", "", "the artifact as REPOSITORY@DIGEST")
	version := flags.String("version", "", "version it was built as. An artifact of a channel has none")
	document := flags.String("sbom", "", "SPDX 2.3 document of the artifact. Default is a scan with syft")
	if err := flags.Parse(args); err != nil {
		return err
	}
	job, err := connect(ctx, getenv, stderr)
	if err != nil {
		return err
	}
	defer job.close()
	scan := func(ctx context.Context, source string) (json.RawMessage, error) {
		if *document != "" {
			return os.ReadFile(*document)
		}
		command := exec.CommandContext(ctx, "syft", "scan", source, "--output", "spdx-json")
		command.Stderr = stderr
		return command.Output()
	}
	return deliver.Attest(ctx, job.issuer, job.registry, job.Job, *name, *image, *version, scan)
}

// runProvenance needs only id-token: write.
func runProvenance(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: cictl provenance FILE")
	}
	file, err := os.Open(args[0])
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	signer := attest.Signer{Token: forge.FromActions(getenv, stderr).Identity}
	bundle, err := signer.Sign(ctx, evidence.Subject{Name: filepath.Base(args[0]), SHA256: hex.EncodeToString(hash.Sum(nil))}, attest.Provenance, nil)
	if err != nil {
		return err
	}
	_, err = stdout.Write(append(bundle, '\n'))
	return err
}

// session is the running job with its access to the registry and to GitHub.
type session struct {
	attest.Job
	github   *github.Client
	registry *registry.Client
	issuer   proof.Issuer
	cache    string
}

func (s session) close() { os.RemoveAll(s.cache) }

func connect(ctx context.Context, getenv func(string) string, stderr io.Writer) (s session, err error) {
	signer := attest.Signer{Token: forge.FromActions(getenv, stderr).Identity}
	if s.Job, err = signer.Job(ctx); err != nil {
		return s, err
	}
	if s.github, err = github.NewClient(github.WithAuthToken(getenv("GH_TOKEN"))); err != nil {
		return s, err
	}
	shared, err := hub.New(s.github, "sphr2k/ci")
	if err != nil {
		return s, err
	}
	if s.registry, err = registry.New(); err != nil {
		return s, err
	}
	login, err := credentials.NewStoreFromDocker(credentials.StoreOptions{})
	if err != nil {
		return s, err
	}
	if s.cache, err = os.MkdirTemp("", "cictl-"); err != nil {
		return s, err
	}
	client := evidence.Client{Cache: s.cache, Credentials: credentials.Credential(login)}
	trust, err := client.Trust(ctx, evidence.GitHub)
	if err != nil {
		s.close()
		return s, err
	}
	s.issuer = proof.NewIssuer(proof.Checker{Client: client, Trust: trust, Approved: proof.Approve(shared)}, signer, s.registry)
	return s, nil
}
