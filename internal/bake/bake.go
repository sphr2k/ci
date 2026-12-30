// Package bake builds the images of a Docker Bake file. A release builds them once and stores them without a tag. What the
// tests start is a part of exactly those images, and their digests are all that a release takes.
package bake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Builder builds one Bake file with one version. The file reads the version from the variable VERSION.
type Builder struct {
	File string
	// Version is `dev` on a pull request.
	Version string
	// Repository and Commit are the source, for the labels of the images.
	Repository, Commit string
	// Platform is the one the tests run on, such as linux/amd64.
	Platform string
	// Docker runs a docker command and returns its output.
	Docker func(ctx context.Context, args ...string) ([]byte, error)
	// Describe reads a published image, see registry.Client.
	Describe func(ctx context.Context, repository, digest string) (mediaType string, platforms map[string]string, err error)
	// Wait has the pauses before an image is pulled again. GHCR can take some seconds to show what was just pushed.
	Wait []time.Duration
}

// docker runs a docker command and returns its output, see Docker.
type docker func(ctx context.Context, args ...string) ([]byte, error)

// pull tries again after each pause.
func (run docker) pull(ctx context.Context, platform, image string, pauses []time.Duration) error {
	pull := func() error {
		_, err := run(ctx, "pull", "--quiet", "--platform", platform, image)
		return err
	}
	for _, wait := range pauses {
		if pull() == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return pull()
}

// Docker runs the docker command. Everything that is not a result goes to the log.
//
// Checked: github.com/moby/moby/client. It has no Bake, and reads neither the login that docker/login-action has stored nor
// the context of a workstation, only DOCKER_HOST. Package bake of github.com/docker/buildx parses a file. The
// command around it, which writes the metadata file, is runBake in its package commands and not exported.
func Docker(log io.Writer, version string) func(ctx context.Context, args ...string) ([]byte, error) {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		command := exec.CommandContext(ctx, "docker", args...)
		command.Stderr, command.Env = log, append(os.Environ(), "VERSION="+version)
		output, err := command.Output()
		if err != nil {
			// The exit status is not that of cictl, so it is only part of the text.
			return nil, fmt.Errorf("docker %s: %v", args[0], err)
		}
		return output, nil
	}
}

// target is one image of the file.
type target struct {
	repository string
	platforms  []string
}

var image = regexp.MustCompile(`^ghcr\.io(?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*){2,}$`)

// targets reads what the file builds. Each image has one tag, the version: a release sets no other one.
func (b Builder) targets(ctx context.Context) (map[string]target, error) {
	output, err := b.Docker(ctx, "buildx", "bake", "--file", b.File, "--print")
	if err != nil {
		return nil, err
	}
	var file struct {
		Target map[string]struct{ Tags, Platforms []string }
	}
	if err := json.Unmarshal(output, &file); err != nil {
		return nil, fmt.Errorf("%s: %w", b.File, err)
	}
	result, repositories := map[string]target{}, map[string]bool{}
	for name, found := range file.Target {
		if len(found.Tags) != 1 {
			return nil, fmt.Errorf("%s: %s needs exactly one tag, found %q", b.File, name, found.Tags)
		}
		repository, versioned := strings.CutSuffix(found.Tags[0], ":"+b.Version)
		if !versioned || !image.MatchString(repository) || repositories[repository] {
			return nil, fmt.Errorf("%s: %s needs an own image on ghcr.io with the tag ${VERSION}, found %q", b.File, name, found.Tags[0])
		}
		if len(found.Platforms) == 0 {
			return nil, fmt.Errorf("%s: %s names no platforms", b.File, name)
		}
		repositories[repository] = true
		result[name] = target{repository, found.Platforms}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("%s has no images", b.File)
	}
	return result, nil
}

func (b Builder) bake(ctx context.Context, args ...string) error {
	const label = "*.labels.org.opencontainers.image"
	_, err := b.Docker(ctx, append([]string{"buildx", "bake", "--file", b.File, "--provenance=false", "--sbom=false",
		"--set", label + ".revision=" + b.Commit, "--set", label + ".source=https://github.com/" + b.Repository}, args...)...)
	return err
}

// Load builds the images for the platform of the tests only, and tags them locally. A pull request publishes nothing.
func (b Builder) Load(ctx context.Context) error {
	if _, err := b.targets(ctx); err != nil {
		return err
	}
	return b.bake(ctx, "--set", "*.platform="+b.Platform, "--load")
}

// Check builds the images for all platforms and keeps none.
func (b Builder) Check(ctx context.Context) error {
	return b.bake(ctx, "--set", "*.output=type=cacheonly")
}

// Image is a published image that has no tag yet.
type Image struct {
	// Name is the target in the Bake file.
	Name string
	// Reference is REPOSITORY@DIGEST.
	Reference string
	// Tested is the digest of the platform that the tests start.
	Tested string
	// Platforms are all of the image, the tested one included.
	Platforms []string
}

// Push builds all images once, stores them without a tag and loads the platform of the tests by its digest. Locally it gets
// the tag with the version, so the tests need no digests.
func (b Builder) Push(ctx context.Context) ([]Image, error) {
	targets, err := b.targets(ctx)
	if err != nil {
		return nil, err
	}
	directory, err := os.MkdirTemp("", "bake-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	metadata := filepath.Join(directory, "metadata.json")
	args := []string{"--metadata-file", metadata, "--set", "*.output=type=image,oci-mediatypes=true,push-by-digest=true,name-canonical=true,push=true"}
	names := slices.Sorted(maps.Keys(targets))
	for _, name := range names {
		// BuildKit refuses to push by digest if there is a tag.
		args = append(args, "--set", name+".tags="+targets[name].repository)
	}
	if err := b.bake(ctx, args...); err != nil {
		return nil, err
	}
	digests, err := read(metadata)
	if err != nil {
		return nil, err
	}
	var result []Image
	for _, name := range names {
		pushed, err := b.load(ctx, name, targets[name], digests[name])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		result = append(result, pushed)
	}
	return result, nil
}

func read(file string) (map[string]string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	// The file also has entries that are no targets.
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	result := map[string]string{}
	for name, entry := range entries {
		var target struct {
			Digest string `json:"containerimage.digest"`
		}
		if json.Unmarshal(entry, &target) == nil && target.Digest != "" {
			result[name] = target.Digest
		}
	}
	return result, nil
}

func (b Builder) load(ctx context.Context, name string, t target, digest string) (Image, error) {
	if digest == "" {
		return Image{}, errors.New("docker has reported no digest")
	}
	_, platforms, err := b.Describe(ctx, t.repository, digest)
	if err != nil {
		return Image{}, err
	}
	result := Image{Name: name, Reference: t.repository + "@" + digest, Tested: platforms[b.Platform], Platforms: slices.Sorted(maps.Keys(platforms))}
	if !slices.Equal(result.Platforms, slices.Sorted(slices.Values(t.platforms))) {
		return result, fmt.Errorf("the registry has the platforms %q, the file names %q", result.Platforms, t.platforms)
	}
	if result.Tested == "" {
		return result, fmt.Errorf("there is nothing to test for %s", b.Platform)
	}
	tested := t.repository + "@" + result.Tested
	if err := docker(b.Docker).pull(ctx, b.Platform, tested, b.Wait); err != nil {
		return result, err
	}
	_, err = b.Docker(ctx, "tag", tested, t.repository+":"+b.Version)
	return result, err
}
