package build

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Cache says where Go keeps what it has downloaded and compiled for a module, and what the content depends on.
type Cache struct {
	// Version is the Go version, such as go1.27.5.
	Version string `json:"GOVERSION"`
	// Modules and Build are directories.
	Modules string `json:"GOMODCACHE"`
	Build   string `json:"GOCACHE"`
	// Dependencies changes with go.mod and go.sum.
	Dependencies string `json:"-"`
}

var moduleDirectory = regexp.MustCompile(`^[a-zA-Z0-9_.-][a-zA-Z0-9_./-]*$`)

// GoCache reads the caches of the module in a directory below the current one.
func GoCache(ctx context.Context, run Runner, directory string) (cache Cache, err error) {
	if !moduleDirectory.MatchString(directory) || strings.Contains(directory, "..") {
		return cache, fmt.Errorf("invalid directory %q", directory)
	}
	// Checked: go/build and runtime. They know the Go that built cictl. Which Go the module selects and what its environment
	// sets is only in cmd/go/internal.
	output, err := run(ctx, Command{Directory: directory, Name: "go", Args: []string{"env", "-json", "GOVERSION", "GOMODCACHE", "GOCACHE"}})
	if err != nil {
		return cache, err
	}
	if err := json.Unmarshal(output, &cache); err != nil {
		return cache, fmt.Errorf("go env: %w", err)
	}
	if cache.Version == "" || cache.Modules == "" || cache.Build == "" {
		return cache, fmt.Errorf("go env is incomplete: %s", output)
	}
	// The digest of what `sha256sum go.mod go.sum` prints. Another format would leave the caches of all callers behind.
	digests := sha256.New()
	for _, name := range []string{"go.mod", "go.sum"} {
		data, err := os.ReadFile(filepath.Join(directory, name))
		if name == "go.sum" && errors.Is(err, fs.ErrNotExist) {
			continue // A module without dependencies has none.
		}
		if err != nil {
			return cache, err
		}
		_, _ = fmt.Fprintf(digests, "%x  %s\n", sha256.Sum256(data), name)
	}
	cache.Dependencies = fmt.Sprintf("%x", digests.Sum(nil))
	return cache, nil
}

// Outputs writes the outputs of a step.
func (c Cache) Outputs(out io.Writer) error {
	_, err := fmt.Fprintf(out, "version=%s\nmodules=%s\nbuild=%s\ndependencies=%s\n", c.Version, c.Modules, c.Build, c.Dependencies)
	return err
}
