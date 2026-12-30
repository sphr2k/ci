package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/sphr2k/ci/internal/build"
	"github.com/sphr2k/ci/internal/registry"
)

// runArtifact builds, starts or publishes an artifact of a Go product. What it publishes, it prints as JSON: the artifacts
// of cictl release. Commit, repository and run come from the job.
func runArtifact(ctx context.Context, command string, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	usage := fmt.Errorf("usage: cictl %s cli|image|provider|packages [flags]", command)
	if len(args) == 0 {
		return usage
	}
	kind := args[0]
	if kind == "packages" && (command == "build" || command == "publish") {
		return runPackages(ctx, command, args[1:], getenv, stdout, stderr)
	}
	flags := flag.NewFlagSet(command+" "+kind, flag.ContinueOnError)
	flags.SetOutput(stderr)
	module := flags.String("module", ".", "directory of the Go module")
	version := flags.String("version", "", "version to release. A pull request has none")
	name := flags.String("name", "", "name of the binary, the image or the provider. The only image of a repository is called runtime")
	target := flags.String("target", "", "Go package of a CLI or an image")
	platform := flags.String("platform", "", "platform of a provider")
	directory := flags.String("directory", "", "where the files are")
	artifacts := flags.String("artifacts", "", "what build image has printed, to start that image")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	p := build.Product{Module: *module, Version: *version, Repository: getenv("GITHUB_REPOSITORY"), Commit: getenv("GITHUB_SHA"), Run: build.Exec(stderr)}
	var published map[string]string
	var err error
	switch command + " " + kind {
	case "build cli":
		return p.CLI(ctx, *target, *name, *directory)
	case "smoke cli":
		return p.SmokeCLI(ctx, *directory, *name)
	case "build provider":
		return p.Provider(ctx, *name, *platform, *directory)
	case "check provider":
		return p.CheckProvider(ctx)
	case "smoke provider":
		return p.SmokeProvider(ctx, *directory, *name)
	case "build image":
		published, err = p.Image(ctx, *name, *target, getenv("GITHUB_RUN_ID")+"-"+getenv("GITHUB_RUN_ATTEMPT"))
	case "smoke image", "publish cli", "publish provider":
		store, connected := registry.New()
		if connected != nil {
			return connected
		}
		switch command + " " + kind {
		case "publish cli":
			published, err = p.PublishCLI(ctx, store, *directory, *name)
		case "publish provider":
			published, err = p.PublishProvider(ctx, store, *directory, *name)
		default:
			var built map[string]string
			if err := read(*artifacts, &built); err != nil {
				return err
			}
			repository, digest, _ := strings.Cut(built[*name], "@")
			_, platforms, err := store.Describe(ctx, repository, digest)
			if err != nil {
				return err
			}
			return p.SmokeImage(ctx, *name, *target, digest, platforms)
		}
	default:
		return usage
	}
	if err != nil {
		return err
	}
	return write(stdout, published)
}

// runGoCache is for actions/go-cache, which only knows the module.
func runGoCache(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: cictl go-cache DIRECTORY")
	}
	cache, err := build.GoCache(ctx, build.Exec(stderr), args[0])
	if err != nil {
		return err
	}
	return setOutputs(getenv, cache.Outputs)
}

// runPackages builds all Workers of a repository or its data, or publishes and signs them.
func runPackages(ctx context.Context, command string, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet(command+" packages", flag.ContinueOnError)
	flags.SetOutput(stderr)
	planFile := flags.String("plan", "", "output of cictl plan. Default is the variable PLAN")
	name := flags.String("product", "", "name of the product in the plan. Workers have none")
	source := flags.String("source", ".", "checkout of the repository")
	directory := flags.String("directory", "", "where the packages are")
	inventory := flags.Bool("sbom", false, "write the inventories that a release needs, with syft")
	if err := flags.Parse(args); err != nil {
		return err
	}
	planned, err := readPlan(*planFile, getenv)
	if err != nil {
		return err
	}
	packages, err := build.Packages(planned, *name)
	if err != nil {
		return err
	}
	if command == "build" {
		p := build.Product{Module: *source, Repository: planned.Repository, Commit: planned.Source, Run: build.Exec(stderr)}
		for _, item := range packages {
			_, _ = fmt.Fprintln(stderr, "Build", item.Name)
			if err := p.Package(ctx, item, *directory, *inventory); err != nil {
				return fmt.Errorf("%s: %w", item.Name, err)
			}
		}
		return nil
	}
	job, err := connect(ctx, getenv, stderr)
	if err != nil {
		return err
	}
	defer job.close()
	attest := func(ctx context.Context, name, image string, sbom json.RawMessage) error {
		return job.issuer.Attest(ctx, name, image, "", func(context.Context, string) (json.RawMessage, error) { return sbom, nil })
	}
	published, err := build.PublishPackages(ctx, job.registry, attest, job.Repository, packages, *directory)
	if err != nil {
		return err
	}
	return write(stdout, published)
}
