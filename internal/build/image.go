package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/sphr2k/ci/internal/record"
)

func (p Product) image(name string) (repository string, err error) {
	if err := p.validate(true); err != nil {
		return "", err
	}
	if repository = record.Place(record.GoImage, p.Repository, name); name == "" || repository == "" {
		return "", errors.New("the image needs a name")
	}
	return repository, nil
}

// Image builds a container image with ko and pushes it. Candidate is a tag that nobody follows, because ko needs one. The
// result is REPOSITORY@DIGEST by the name of the artifact.
func (p Product) Image(ctx context.Context, name, target, candidate string) (map[string]string, error) {
	repository, err := p.image(name)
	if err != nil {
		return nil, err
	}
	args := []string{"build", "--bare", "--sbom=none", "--platform=" + strings.Join(record.Platforms(record.GoImage), ","), "--tags=candidate-" + candidate}
	for _, kind := range []string{"annotation", "label"} {
		args = append(args, "--image-"+kind+"="+ocispec.AnnotationVersion+"="+p.Version, "--image-"+kind+"="+ocispec.AnnotationRevision+"="+p.Commit)
	}
	// Checked: pkg/build and pkg/commands of github.com/google/ko. They cannot compile either: they start `go list` and
	// `go build` themselves, so a process would remain.
	// GOFLAGS separates flags at spaces. The quotes keep the linker flags together.
	output, err := p.Run(ctx, Command{Directory: p.Module, Env: []string{"KO_DOCKER_REPO=" + repository, "CGO_ENABLED=0", "GOFLAGS='-ldflags=" + p.ldflags() + "'"},
		Name: "ko", Args: append(args, target)})
	if err != nil {
		return nil, err
	}
	_, pushed, _ := strings.Cut(strings.TrimSpace(string(output)), "@")
	if !digest.MatchString(pushed) {
		return nil, errors.New("ko returned no digest")
	}
	return map[string]string{name: repository + "@" + pushed}, nil
}

// SmokeImage starts the image on this machine, without network or write access.
func (p Product) SmokeImage(ctx context.Context, name, target, digest string, platforms map[string]string) error {
	repository, err := p.image(name)
	if err != nil {
		return err
	}
	// Docker images run on Linux, also on another host.
	_, architecture := split(native())
	child := platforms["linux/"+architecture]
	if child == "" {
		return fmt.Errorf("%s has no image for linux/%s", digest, architecture)
	}
	reference := repository + "@" + child
	// Checked: github.com/moby/moby/client. It reads neither the login that docker/login-action has stored nor the context of a
	// workstation, only DOCKER_HOST.
	docker := func(args ...string) ([]byte, error) { return p.Run(ctx, Command{Name: "docker", Args: args}) }
	if _, err := docker("pull", "--quiet", reference); err != nil {
		return err
	}
	output, err := docker("image", "inspect", reference)
	if err != nil {
		return err
	}
	var images []struct {
		Config struct{ Labels map[string]string }
	}
	if err := json.Unmarshal(output, &images); err != nil || len(images) != 1 {
		return errors.Join(err, errors.New("docker does not know the image"))
	}
	if labels := images[0].Config.Labels; labels[ocispec.AnnotationVersion] != p.Version || labels[ocispec.AnnotationRevision] != p.Commit {
		return errors.New("the labels of the image name another version or commit")
	}
	if output, err = docker(slices.Concat([]string{"run", "--rm", "--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges"},
		[]string{reference, "--build-info"})...); err != nil {
		return err
	}
	return p.checkInfo(output, path.Base(target))
}
