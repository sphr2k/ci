package bake

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Container builds the image that belongs to the Workers of a repository. Its file has no version and no labels: an image
// that did not change keeps its digest, and nobody rolls it out again.
type Container struct {
	// File is the Bake file. The image is its target `image`.
	File string
	// Repository of the image, such as ghcr.io/sphr2k/app/app-image.
	Repository string
	// Platform is the only one, such as linux/amd64.
	Platform string
	// Smoke is the entry point and its arguments. An empty entry point is that of the image.
	Smoke []string
	// Docker runs a docker command and returns its output.
	Docker func(ctx context.Context, args ...string) ([]byte, error)
	// Index puts a published image into an index, see registry.Client.
	Index func(ctx context.Context, repository, digest, platform string) (string, error)
	// Wait has the pauses before an image is pulled again.
	Wait []time.Duration
}

const (
	only = "image"
	// layers is a tag with the layers of earlier builds. Without them, every build of the same source would be another image.
	layers = ":layers"
)

func (c Container) bake(ctx context.Context, args ...string) error {
	_, err := c.Docker(ctx, append(append([]string{"buildx", "bake", "--file", c.File, "--provenance=false", "--sbom=false",
		"--set", only + ".platform=" + c.Platform, "--set", only + ".cache-from=type=registry,ref=" + c.Repository + layers}, args...), only)...)
	return err
}

// Load builds the image and starts it. A pull request publishes nothing, also no layers.
func (c Container) Load(ctx context.Context) error {
	image := c.Repository + ":dev"
	if err := c.bake(ctx, "--set", only+".tags="+image, "--load"); err != nil {
		return err
	}
	return c.start(ctx, image)
}

// Push builds the image once, stores it without a tag, starts exactly that one and returns REPOSITORY@DIGEST.
func (c Container) Push(ctx context.Context) (string, error) {
	directory, err := os.MkdirTemp("", "bake-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	metadata := filepath.Join(directory, "metadata.json")
	if err := c.bake(ctx, "--metadata-file", metadata, "--set", only+".tags="+c.Repository,
		"--set", only+".cache-to=type=registry,mode=max,ref="+c.Repository+layers,
		"--set", only+".output=type=image,oci-mediatypes=true,push-by-digest=true,name-canonical=true,push=true"); err != nil {
		return "", err
	}
	digests, err := read(metadata)
	if err != nil {
		return "", err
	}
	if digests[only] == "" {
		return "", errors.New("docker has reported no digest")
	}
	pushed := c.Repository + "@" + digests[only]
	if err := docker(c.Docker).pull(ctx, c.Platform, pushed, c.Wait); err != nil {
		return "", err
	}
	if err := c.start(ctx, pushed); err != nil {
		return "", err
	}
	index, err := c.Index(ctx, c.Repository, digests[only], c.Platform)
	if err != nil {
		return "", err
	}
	return c.Repository + "@" + index, nil
}

// start runs the image without network, write access or privileges.
func (c Container) start(ctx context.Context, image string) error {
	if len(c.Smoke) == 0 {
		return errors.New("the image needs a command that shows that it starts")
	}
	args := []string{"run", "--rm", "--platform", c.Platform, "--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges"}
	if c.Smoke[0] != "" {
		args = append(args, "--entrypoint", c.Smoke[0])
	}
	if _, err := c.Docker(ctx, append(append(args, image), c.Smoke[1:]...)...); err != nil {
		return fmt.Errorf("the image does not start: %w", err)
	}
	return nil
}
