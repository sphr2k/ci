package main

import (
	"context"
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
	usage := fmt.Errorf("usage: cictl %s cli|image|provider [flags]", command)
	if len(args) == 0 {
		return usage
	}
	kind := args[0]
	flags := flag.NewFlagSet(command+" "+kind, flag.ContinueOnError)
	flags.SetOutput(stderr)
	module := flags.String("module", ".", "directory of the Go module")
	version := flags.String("version", "", "version to release. A pull request has none")
	name := flags.String("name", "", "name of the binary, the image or the provider. The only image of a repository is called runtime")
	target := flags.String("target", "", "Go package of a CLI or an image")
	platform := flags.String("platform", "", "platform of a provider")
	directory := flags.String("directory", "", "where the files are")
	image := flags.String("image", "", "image to start, REPOSITORY@DIGEST")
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
			repository, digest, _ := strings.Cut(*image, "@")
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
