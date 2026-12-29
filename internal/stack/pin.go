package stack

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/sphr2k/ci/internal/record"
)

const (
	pinFile = "release-pin.json"
	// minimumFile has the oldest revision of sphr2k/ci that may have made a deployed release. The deployment repository
	// raises it when an older one has a defect that matters for security.
	minimumFile = "delivery/ci-minimum-revision"
	shared      = "sphr2k/ci"
)

var (
	pinText = regexp.MustCompile(`^ghcr\.io/([a-z0-9][a-z0-9-]*/[a-z0-9][a-z0-9_.-]*)-release:([a-z0-9][a-z0-9-]*)@(sha256:[0-9a-f]{64})$`)
	commit  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Pin is the release that a stack rolls out.
type Pin struct{ Repository, Channel, Digest string }

func readPin(root fs.FS, name string) (Pin, error) {
	content, err := fs.ReadFile(root, "stacks/"+name+"/"+pinFile)
	if err != nil {
		return Pin{}, err
	}
	var file struct {
		Artifact string `json:"artifact"`
	}
	if err := decode(content, &file); err != nil {
		return Pin{}, fmt.Errorf("%s of %s: %w", pinFile, name, err)
	}
	match := pinText.FindStringSubmatch(file.Artifact)
	if match == nil {
		return Pin{}, fmt.Errorf("%s of %s names no release", pinFile, name)
	}
	return Pin{match[1], match[2], match[3]}, nil
}

// Records reads and checks release records.
type Records interface {
	PullRecord(ctx context.Context, repository, digest string) ([]byte, error)
	// VerifyRecord checks the signature of a record, and that its signer is on main of sphr2k/ci.
	VerifyRecord(ctx context.Context, release record.Release, digest string) error
	History(repository string) (History, error)
}

// History is the main branch of a repository.
type History interface {
	// Main returns the tip of main. It fails if main is not protected.
	Main(ctx context.Context) (string, error)
	// Ancestor reports whether older comes before newer.
	Ancestor(ctx context.Context, older, newer string) (bool, error)
}

// onMain reports whether a commit is on protected main of a repository, and not before the oldest one, if that is given.
func onMain(ctx context.Context, records Records, repository, commit, oldest string) (bool, error) {
	history, err := records.History(repository)
	if err != nil {
		return false, err
	}
	tip, err := history.Main(ctx)
	if err != nil {
		return false, err
	}
	if commit != tip {
		if before, err := history.Ancestor(ctx, commit, tip); err != nil || !before {
			return false, err
		}
	}
	if oldest == "" || oldest == commit {
		return true, nil
	}
	return history.Ancestor(ctx, oldest, commit)
}

// pinned checks the pinned release of a stack and returns its components as REPOSITORY@DIGEST. A stack without a pin has
// none.
func pinned(ctx context.Context, records Records, root fs.FS, name string) (map[string]string, error) {
	pin, err := readPin(root, name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	data, err := records.PullRecord(ctx, record.Location(pin.Repository), pin.Digest)
	if err != nil {
		return nil, err
	}
	release, err := record.Decode(data, pin.Repository)
	if err != nil {
		return nil, err
	}
	if release.Schema != record.Continuous {
		return nil, errors.New("a stack rolls out only releases of a channel")
	}
	// First what the owner of the pull request can correct.
	if err := declared(root, name, pin, release); err != nil {
		return nil, err
	}
	if err := trusted(ctx, records, root, release); err != nil {
		return nil, err
	}
	if err := records.VerifyRecord(ctx, release, pin.Digest); err != nil {
		return nil, fmt.Errorf("signature of the release: %w", err)
	}
	result := map[string]string{}
	for component, artifact := range release.Artifacts {
		result[component] = artifact.Repository + "@" + artifact.Digest
	}
	return result, nil
}

func trusted(ctx context.Context, records Records, root fs.FS, release record.Release) error {
	text, err := fs.ReadFile(root, minimumFile)
	if err != nil {
		return err
	}
	minimum := strings.TrimSpace(string(text))
	if !commit.MatchString(minimum) {
		return fmt.Errorf("%s names no commit", minimumFile)
	}
	revisions := []string{release.Signer.Revision}
	for _, artifact := range release.Artifacts {
		revisions = append(revisions, artifact.Signer.Revision)
	}
	slices.Sort(revisions)
	for _, revision := range slices.Compact(revisions) {
		if accepted, err := onMain(ctx, records, shared, revision, minimum); err != nil {
			return err
		} else if !accepted {
			return fmt.Errorf("the release was made by %.12s of %s, which is not on main or older than %s allows", revision, shared, minimumFile)
		}
	}
	if accepted, err := onMain(ctx, records, release.Repository, release.Source, ""); err != nil {
		return err
	} else if !accepted {
		return fmt.Errorf("the released commit %.12s is not on main of %s", release.Source, release.Repository)
	}
	return nil
}

// declared compares a release with what the stacks say they roll out, so that nothing is left out without a word.
func declared(root fs.FS, name string, pin Pin, release record.Release) error {
	files, err := fs.Glob(root, "stacks/*/"+pinFile)
	if err != nil {
		return err
	}
	covered := map[string]bool{}
	var missing []string
	for _, file := range files {
		other := path.Base(path.Dir(file))
		found, err := readPin(root, other)
		if err != nil {
			return err
		}
		if found.Repository != pin.Repository || found.Channel != pin.Channel {
			continue
		}
		components, err := components(root, other)
		if err != nil {
			return err
		}
		for _, component := range components {
			covered[component] = true
			if _, exists := release.Artifacts[component]; !exists && other == name {
				missing = append(missing, component)
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the release lacks %s", strings.Join(missing, ", "))
	}
	var unknown []string
	for component := range release.Artifacts {
		if !covered[component] {
			unknown = append(unknown, component)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return fmt.Errorf("no stack declares %s, which the release contains. Add them to this pull request", strings.Join(unknown, ", "))
	}
	return nil
}

// components are what a stack rolls out of its release.
func components(root fs.FS, name string) ([]string, error) {
	directory, err := fs.Sub(root, "stacks/"+name)
	if err != nil {
		return nil, err
	}
	config, err := ReadConfig(directory)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	switch {
	case config.PortalConfig != "":
		content, err := fs.ReadFile(directory, config.PortalConfig)
		if err != nil {
			return nil, err
		}
		return portalComponents(content)
	case len(config.Components) > 0:
		return slices.Sorted(slices.Values(config.Components)), nil
	}
	return []string{name}, nil
}

// portalComponents returns the managed servers, the Workers and the images of a portal configuration.
func portalComponents(content []byte) ([]string, error) {
	var file struct {
		Servers []struct {
			ID         string `yaml:"id"`
			Deployment string `yaml:"deployment"`
			Worker     struct {
				Image string `yaml:"containerImage"`
			} `yaml:"worker"`
		} `yaml:"servers"`
		Workers []struct {
			ID    string `yaml:"id"`
			Image string `yaml:"containerImage"`
		} `yaml:"workers"`
	}
	if err := yaml.Unmarshal(content, &file); err != nil {
		return nil, fmt.Errorf("portal configuration: %w", err)
	}
	var found []string
	for _, server := range file.Servers {
		if server.Deployment == "managed" {
			found = append(found, server.ID)
		}
		found = append(found, server.Worker.Image)
	}
	for _, worker := range file.Workers {
		found = append(found, worker.ID, worker.Image)
	}
	slices.Sort(found)
	found = slices.DeleteFunc(slices.Compact(found), func(name string) bool { return name == "" })
	if len(found) == 0 {
		return nil, errors.New("the portal configuration declares nothing")
	}
	return found, nil
}
