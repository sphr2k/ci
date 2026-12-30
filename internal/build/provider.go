package build

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sphr2k/ci/internal/record"
)

const providerPrefix = "terraform-provider-"

// number is the version as OpenTofu writes it. A pull request has none, and OpenTofu refuses to install 0.0.0.
func (p Product) number() string {
	if p.Version == "" {
		return "0.0.1"
	}
	return strings.TrimPrefix(p.Version, "v")
}

func (p Product) providerFiles(directory, provider string) map[string]string {
	files := map[string]string{}
	for _, platform := range record.Platforms(record.Provider) {
		files[platform] = filepath.Join(directory, providerPrefix+provider+"_"+p.number()+"_"+strings.ReplaceAll(platform, "/", "_")+".zip")
	}
	return files
}

func (p Product) providerBinary(provider string) string {
	return providerPrefix + provider + "_v" + p.number()
}

// builder compiles the Go module of a provider, which is not the provider but its builder. `go run` would build it for the
// other platform as well, so it is built once for this machine. See CLI for the API that was checked.
func (p Product) builder(ctx context.Context, work string) (string, error) {
	path := filepath.Join(work, "builder")
	return path, p.inModule(ctx, nil, "go", "build", "-o", path, ".")
}

func (p Product) inModule(ctx context.Context, env []string, name string, args ...string) error {
	_, err := p.Run(ctx, Command{Directory: p.Module, Env: env, Name: name, Args: args})
	return err
}

// CheckProvider changes the source of an OpenTofu provider and tests the changes, without building the provider.
func (p Product) CheckProvider(ctx context.Context) error {
	work, err := os.MkdirTemp("", "provider-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	builder, err := p.builder(ctx, work)
	if err != nil {
		return err
	}
	return p.inModule(ctx, nil, builder, "-check")
}

// Provider builds an OpenTofu provider for one platform.
func (p Product) Provider(ctx context.Context, provider, platform, output string) error {
	if err := p.validate(false); err != nil {
		return err
	}
	path, known := p.providerFiles(output, provider)[platform]
	if !known || !providerName.MatchString(provider) {
		return fmt.Errorf("cannot build provider %q for %q", provider, platform)
	}
	work, err := os.MkdirTemp("", "provider-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	builder, err := p.builder(ctx, work)
	if err != nil {
		return err
	}
	if platform == "linux/amd64" {
		if err := p.inModule(ctx, nil, builder, "-check"); err != nil {
			return err
		}
	}
	goos, goarch := split(platform)
	executable := filepath.Join(work, "out", p.providerBinary(provider))
	if err := os.Mkdir(filepath.Dir(executable), 0o755); err != nil {
		return err
	}
	if err := p.inModule(ctx, []string{"GOOS=" + goos, "GOARCH=" + goarch, "CGO_ENABLED=0"}, builder, "-version", p.number(), "-output", executable); err != nil {
		return err
	}
	if err := os.MkdirAll(output, 0o755); err != nil {
		return err
	}
	return zipped(executable, path)
}

func zipped(executable, path string) (err error) {
	content, err := os.ReadFile(executable)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	archive := zip.NewWriter(file)
	// A constant time gives the same bytes for the same executable.
	header := &zip.FileHeader{Name: filepath.Base(executable), Method: zip.Deflate, Modified: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)}
	header.SetMode(0o755)
	entry, err := archive.CreateHeader(header)
	if err != nil {
		return err
	}
	if _, err := entry.Write(content); err != nil {
		return err
	}
	return archive.Close()
}

func (p Product) validateProvider(directory, provider string) error {
	if !providerName.MatchString(provider) {
		return fmt.Errorf("invalid provider name %q", provider)
	}
	files := p.providerFiles(directory, provider)
	if err := exactly(directory, slices.Collect(maps.Values(files))); err != nil {
		return err
	}
	for _, platform := range sorted(files) {
		if err := p.checkZip(files[platform], provider); err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(files[platform]), err)
		}
	}
	return nil
}

func (p Product) checkZip(path, provider string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > archiveLimit {
		return errors.New("not a file of a valid size")
	}
	archive, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer func() { _ = archive.Close() }()
	if len(archive.File) != 1 || archive.File[0].Name != p.providerBinary(provider) || archive.File[0].UncompressedSize64 == 0 || archive.File[0].Mode() != 0o755 {
		return errors.New("expected one executable provider")
	}
	return nil
}

// SmokeProvider lets OpenTofu install the package of this machine and start the provider to read its schema.
func (p Product) SmokeProvider(ctx context.Context, directory, provider string) error {
	if err := errors.Join(p.validate(false), p.validateProvider(directory, provider)); err != nil {
		return err
	}
	source, found := p.providerFiles(directory, provider)[native()]
	if !found {
		return fmt.Errorf("there is no provider for %s", native())
	}
	work, err := os.MkdirTemp("", "provider-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	address := "registry.opentofu.org/ci/" + provider
	mirror, root, config := filepath.Join(work, "mirror"), filepath.Join(work, "root"), filepath.Join(work, "cli.tfrc")
	settings, err := json.Marshal(map[string]any{"terraform": map[string]any{"required_providers": map[string]any{
		provider: map[string]string{"source": address, "version": p.number()}}}})
	if err != nil {
		return err
	}
	if err := errors.Join(os.MkdirAll(filepath.Join(mirror, address), 0o755), os.Mkdir(root, 0o755),
		os.WriteFile(config, fmt.Appendf(nil, "provider_installation {\n  filesystem_mirror {\n    path = %q\n  }\n}\n", mirror), 0o600),
		os.WriteFile(filepath.Join(root, "main.tf.json"), settings, 0o600),
		duplicate(source, filepath.Join(mirror, address, filepath.Base(source)))); err != nil {
		return err
	}
	// Checked: github.com/hashicorp/terraform-exec. It starts the same command. OpenTofu has its installer of providers and the
	// client for their schema in internal packages.
	tofu := func(args ...string) ([]byte, error) {
		return p.Run(ctx, Command{Directory: root, Env: []string{"TF_CLI_CONFIG_FILE=" + config}, Name: "tofu", Args: args})
	}
	if _, err := tofu("init", "-no-color"); err != nil {
		return err
	}
	output, err := tofu("providers", "schema", "-json")
	if err != nil {
		return err
	}
	var schema struct {
		Providers map[string]json.RawMessage `json:"provider_schemas"`
	}
	if err := json.Unmarshal(output, &schema); err != nil {
		return err
	}
	if !slices.Equal(sorted(schema.Providers), []string{address}) {
		return errors.New("the provider returned no schema")
	}
	return nil
}

func duplicate(from, to string) (err error) {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	target, err := os.Create(to)
	if err != nil {
		return err
	}
	_, err = io.Copy(target, source)
	return errors.Join(err, target.Close())
}

// PublishProvider stores the packages without a tag, in the format of an OpenTofu mirror in a registry:
// https://opentofu.org/docs/cli/oci_registries/provider-mirror/
func (p Product) PublishProvider(ctx context.Context, registry Publisher, directory, provider string) (map[string]string, error) {
	if err := errors.Join(p.validate(true), p.validateProvider(directory, provider)); err != nil {
		return nil, err
	}
	return p.publish(ctx, registry, record.Provider, providerPrefix+provider, Index{Type: "application/vnd.opentofu.provider",
		FileType: "application/vnd.opentofu.provider-target", MediaType: "archive/zip", Files: p.providerFiles(directory, provider)})
}
