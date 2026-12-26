// Package deploy brings one released component live. A configuration names the component and its target:
//
//	{"reference": "ghcr.io/owner/app/api@sha256:…", "worker": {…}}
//
// The target decides everything else: which type of artifact it accepts, how it goes live, how its health is checked, and
// how the previous version returns. A new kind of target is a new key, not a new command. What is special about one
// deployment, such as its health check, belongs in the configuration.
package deploy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/sphr2k/ci/internal/registry"
)

const (
	workerPackage = "application/vnd.mcp-gateway.worker-build-output.v1"
	dataPackage   = "application/vnd.sphr2k.data.v1"
	maxFile       = 64 << 20
)

// Config is one deployment. It names exactly one target.
type Config struct {
	// Reference is the verified component, REPOSITORY@DIGEST. A portal server has none.
	Reference    string        `json:"reference"`
	Worker       *Worker       `json:"worker"`
	Bucket       *Bucket       `json:"bucket"`
	PortalServer *PortalServer `json:"portalServer"`
}

// Environment is what a deployment works with.
type Environment struct {
	Registry *registry.Client
	// Transport reaches Cloudflare, the storage and the deployed service.
	Transport http.RoundTripper
	Getenv    func(string) string
	Log       io.Writer
	// Pause is the unit of all waiting. Tests set it to 0.
	Pause time.Duration
}

// target is what a component is deployed to.
type target interface {
	// accepts is the type of the component. It is empty if the target needs none.
	accepts() string
	deploy(ctx context.Context, e Environment, c component) error
}

// component is the content of a released package.
type component struct {
	name, digest string
	files        map[string][]byte
}

var reference = regexp.MustCompile(`^([a-z0-9][a-z0-9.-]*(?:/[a-z0-9][a-z0-9._-]*)+)@(sha256:[a-f0-9]{64})$`)

// Parse reads a configuration. It refuses fields that it does not know: a misspelled health check would check nothing.
func Parse(text string) (Config, error) {
	var config Config
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		// The text has secrets, and an error of the decoder can quote it.
		return config, errors.New("the configuration is no valid JSON or has an unknown field")
	}
	return config, nil
}

func (c Config) target() (target, error) {
	var found []target
	if c.Worker != nil {
		found = append(found, c.Worker)
	}
	if c.Bucket != nil {
		found = append(found, c.Bucket)
	}
	if c.PortalServer != nil {
		found = append(found, c.PortalServer)
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("the configuration needs exactly one target, found %d", len(found))
	}
	return found[0], nil
}

// Run deploys and returns only when the component is live. The caller has verified the release that names it.
func Run(ctx context.Context, e Environment, config Config) error {
	to, err := config.target()
	if err != nil {
		return err
	}
	if to.accepts() == "" {
		if config.Reference != "" {
			return errors.New("this target takes no component")
		}
		return to.deploy(ctx, e, component{})
	}
	match := reference.FindStringSubmatch(config.Reference)
	if match == nil {
		return errors.New("the component is not pinned by digest")
	}
	archive, err := e.Registry.PullPackage(ctx, match[1], match[2], to.accepts())
	if err != nil {
		return err
	}
	files, err := unpack(archive)
	if err != nil {
		return err
	}
	return to.deploy(ctx, e, component{path.Base(match[1]), match[2], files})
}

func unpack(archive []byte) (map[string][]byte, error) {
	compressed, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	reader := tar.NewReader(compressed)
	for {
		entry, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		if entry.Typeflag == tar.TypeDir {
			continue
		}
		_, twice := files[entry.Name]
		if entry.Typeflag != tar.TypeReg || twice || !filepath.IsLocal(entry.Name) || path.Clean(entry.Name) != entry.Name || entry.Size > maxFile {
			return nil, fmt.Errorf("unexpected entry %q in the package", entry.Name)
		}
		if files[entry.Name], err = io.ReadAll(reader); err != nil {
			return nil, err
		}
	}
}

func (e Environment) sleep(ctx context.Context, units int) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(units) * e.Pause):
		return nil
	}
}

// login is a registry that belongs to the target.
func (e Environment) login(host, user, password string) *registry.Client {
	return registry.Connect(e.Transport, auth.StaticCredential(host, auth.Credential{Username: user, Password: password}), 2*e.Pause, 5*e.Pause)
}
