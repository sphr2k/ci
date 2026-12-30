package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/google/go-github/v94/github"
	"oras.land/oras-go/v2/registry/remote/credentials"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/internal/attest"
	"github.com/sphr2k/ci/internal/forge"
	"github.com/sphr2k/ci/internal/hub"
	"github.com/sphr2k/ci/internal/proof"
	"github.com/sphr2k/ci/internal/registry"
	"github.com/sphr2k/ci/internal/release"
)

// runRelease needs GH_TOKEN with contents: write, a docker login that may write packages, and id-token: write.
func runRelease(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("release", flag.ContinueOnError)
	flags.SetOutput(stderr)
	planFile := flags.String("plan", "", "output of cictl plan. Default is the variable PLAN")
	name := flags.String("product", "", "name of the product in the plan. The only product of a repository has none")
	directory := flags.String("artifacts", "", "directory with what the build commands have printed, one file each. Completing a release needs none")
	if err := flags.Parse(args); err != nil {
		return err
	}
	planned, err := readPlan(*planFile, getenv)
	if err != nil {
		return err
	}
	artifacts, err := release.Collect(*directory)
	if err != nil {
		return err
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
	publisher := release.Publisher{Repository: job.Repository, Commit: job.Commit, Signer: proof.Identity(job.Job), Registry: job.registry, GitHub: source, Evidence: job.issuer}
	result, err := publisher.Release(ctx, planned, *name, artifacts)
	if err != nil {
		return err
	}
	return write(stdout, result)
}

// runAttest needs a docker login that may write packages, id-token: write, GH_TOKEN to read sphr2k/ci, and syft.
func runAttest(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) error {
	flags := flag.NewFlagSet("attest", flag.ContinueOnError)
	flags.SetOutput(stderr)
	file := flags.String("artifacts", "", "what the build command has printed")
	version := flags.String("version", "", "version it was built as. An artifact of a channel has none")
	if err := flags.Parse(args); err != nil {
		return err
	}
	var artifacts map[string]string
	if err := read(*file, &artifacts); err != nil {
		return err
	}
	if len(artifacts) == 0 {
		return errors.New("there is nothing to attest")
	}
	job, err := connect(ctx, getenv, stderr)
	if err != nil {
		return err
	}
	defer job.close()
	// Checked: syft.CreateSBOM of github.com/anchore/syft. It does not know the settings of the command, which are in
	// cmd/syft/internal and differ: the command also writes the SHA-1 of a file, the API only its SHA-256.
	scan := func(ctx context.Context, source string) (json.RawMessage, error) {
		command := exec.CommandContext(ctx, "syft", "scan", source, "--output", "spdx-json")
		command.Stderr = stderr
		return command.Output()
	}
	for _, name := range slices.Sorted(maps.Keys(artifacts)) {
		if err := job.issuer.Attest(ctx, name, artifacts[name], *version, scan); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

// runReceipt needs what attest needs, without syft. To verify, the docker login only has to read packages.
func runReceipt(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) error {
	if len(args) != 2 || args[0] != "sign" && args[0] != "verify" {
		return errors.New("usage: cictl receipt sign|verify MODULE")
	}
	job, err := connect(ctx, getenv, stderr)
	if err != nil {
		return err
	}
	defer job.close()
	if args[0] == "sign" {
		return job.issuer.SignReceipt(ctx, job.Job, args[1])
	}
	return job.checker.VerifyReceipt(ctx, job.Job, args[1])
}

// runSelf publishes the cictl of this commit for actions/cictl. It needs id-token: write and a docker login that
// may write packages.
func runSelf(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: cictl self DIRECTORY")
	}
	commit := getenv("GITHUB_SHA")
	if commit == "" {
		return errors.New("GITHUB_SHA is empty")
	}
	client, err := registry.New()
	if err != nil {
		return err
	}
	signer := attest.Signer{Token: forge.FromActions(getenv, stderr).Identity}
	for _, platform := range []string{"linux-amd64", "linux-arm64"} {
		name := "cictl-" + platform
		data, err := os.ReadFile(filepath.Join(args[0], name))
		if err != nil {
			return err
		}
		hash := sha256.Sum256(data)
		bundle, err := signer.Sign(ctx, evidence.Subject{Name: name, SHA256: hex.EncodeToString(hash[:])}, attest.Provenance, nil)
		if err != nil {
			return err
		}
		if err := client.PushSigned(ctx, "ghcr.io/sphr2k/ci/cictl", commit+"-"+platform, "application/vnd.sphr2k.cictl.v1", name, data, bundle); err != nil {
			return err
		}
	}
	return nil
}

// access is the registry and GitHub, with the login of the job.
type access struct {
	github   *github.Client
	registry *registry.Client
	checker  proof.Checker
	cache    string
}

func (a access) close() { _ = os.RemoveAll(a.cache) }

func open(ctx context.Context, getenv func(string) string) (a access, err error) {
	if a.github, err = githubClient(getenv); err != nil {
		return a, err
	}
	shared, err := hub.New(a.github, "sphr2k/ci")
	if err != nil {
		return a, err
	}
	if a.registry, err = registry.New(); err != nil {
		return a, err
	}
	login, err := credentials.NewStoreFromDocker(credentials.StoreOptions{})
	if err != nil {
		return a, err
	}
	if a.cache, err = os.MkdirTemp("", "cictl-"); err != nil {
		return a, err
	}
	client := evidence.Client{Cache: a.cache, Credentials: credentials.Credential(login)}
	trust, err := client.Trust(ctx, evidence.GitHub)
	if err != nil {
		a.close()
		return a, err
	}
	a.checker = proof.Checker{Client: client, Trust: trust, Approved: proof.Approve(shared)}
	return a, nil
}

// session is the running job, which can sign.
type session struct {
	access
	attest.Job
	issuer proof.Issuer
}

func connect(ctx context.Context, getenv func(string) string, stderr io.Writer) (s session, err error) {
	signer := attest.Signer{Token: forge.FromActions(getenv, stderr).Identity}
	if s.Job, err = signer.Job(ctx); err != nil {
		return s, err
	}
	if s.access, err = open(ctx, getenv); err != nil {
		return s, err
	}
	s.issuer = proof.NewIssuer(s.checker, signer, s.registry)
	return s, nil
}
