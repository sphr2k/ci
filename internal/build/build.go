// Package build builds the artifacts of a Go product, starts them and publishes them without a tag.
package build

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
	"runtime"
	"slices"
	"strings"

	"github.com/sphr2k/ci/internal/record"
	"github.com/sphr2k/ci/internal/version"
)

// Command is one command to run. Env is added to the environment of this process.
type Command struct {
	Directory string
	Env       []string
	Name      string
	Args      []string
}

// Runner runs a command and returns its output.
type Runner func(ctx context.Context, c Command) ([]byte, error)

// Exec runs commands on this machine. Everything that is not output goes to the log. It is for programs that no Go API
// replaces: each call says which one was checked and what it lacks. A caller's own program and what was just built are run
// because running them is the task.
func Exec(log io.Writer) Runner {
	return func(ctx context.Context, c Command) ([]byte, error) {
		command := exec.CommandContext(ctx, c.Name, c.Args...)
		command.Dir, command.Stderr, command.Env = c.Directory, log, append(os.Environ(), c.Env...)
		output, err := command.Output()
		if err != nil {
			// The exit status is not that of cictl, so it is only part of the text.
			return nil, fmt.Errorf("%s: %v", filepath.Base(c.Name), err)
		}
		return output, nil
	}
}

// Product is what all artifacts of a build share.
type Product struct {
	// Module is the directory of the Go module.
	Module string
	// Version is empty on a pull request. Its artifacts are never published.
	Version string
	// Repository and Commit are the source.
	Repository, Commit string
	Run                Runner
}

// Publisher stores an index with one file for each platform.
type Publisher interface {
	PushFiles(ctx context.Context, repository string, index Index) (digest string, err error)
}

// Index describes files for several platforms that are published together.
type Index struct {
	Version, Commit string
	// Type is optional. FileType and MediaType say what each file is.
	Type, FileType, MediaType string
	Files                     map[string]string
}

var (
	binaryName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	providerName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	digest       = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

func (p Product) validate(released bool) error {
	if p.Version == "" && !released {
		return nil
	}
	if !version.Stable(p.Version) {
		return fmt.Errorf("invalid version %q", p.Version)
	}
	return nil
}

// ldflags set what the binary says about itself.
func (p Product) ldflags() string {
	if p.Version == "" {
		return ""
	}
	return "-s -w -X main.version=" + p.Version + " -X main.sourceRevision=" + p.Commit
}

// buildInfo is what every released binary prints with --build-info.
type buildInfo struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Revision string `json:"sourceRevision"`
}

func (p Product) checkInfo(output []byte, name string) error {
	var got buildInfo
	if err := json.Unmarshal(output, &got); err != nil {
		return fmt.Errorf("--build-info: %w", err)
	}
	if want := (buildInfo{name, p.Version, p.Commit}); got != want {
		return fmt.Errorf("--build-info says %+v, want %+v", got, want)
	}
	return nil
}

// native is the platform of this machine.
func native() string { return runtime.GOOS + "/" + runtime.GOARCH }

func split(platform string) (goos, goarch string) {
	goos, goarch, _ = strings.Cut(platform, "/")
	return goos, goarch
}

// exactly checks that a directory holds these regular files and nothing else.
func exactly(directory string, files []string) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	var got, want []string
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", entry.Name())
		}
		got = append(got, entry.Name())
	}
	for _, path := range files {
		want = append(want, filepath.Base(path))
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return fmt.Errorf("expected the files %q, found %q", want, got)
	}
	return nil
}

func (p Product) publish(ctx context.Context, registry Publisher, builder, name string, index Index) (map[string]string, error) {
	repository := record.Place(builder, p.Repository, name)
	if repository == "" {
		return nil, errors.New("this artifact has no place in the registry")
	}
	index.Version, index.Commit = p.Version, p.Commit
	digest, err := registry.PushFiles(ctx, repository, index)
	return map[string]string{name: repository + "@" + digest}, err
}

func sorted[T any](values map[string]T) []string { return slices.Sorted(maps.Keys(values)) }
