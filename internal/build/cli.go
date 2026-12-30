package build

import (
	"archive/tar"
	"compress/gzip"
	"context"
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
	"github.com/sphr2k/ci/internal/source"
)

const (
	archiveLimit = 128 << 20
	binaryLimit  = 256 << 20
)

func cliFiles(directory, binary string) map[string]string {
	files := map[string]string{}
	for _, platform := range record.Platforms(record.GoCLI) {
		files[platform] = filepath.Join(directory, binary+"_"+strings.ReplaceAll(platform, "/", "_")+".tar.gz")
	}
	return files
}

// CLI builds a command-line tool for all platforms, one archive for each. The same commit and version always give the same
// bytes.
func (p Product) CLI(ctx context.Context, target, binary, output string) error {
	if err := p.validate(false); err != nil {
		return err
	}
	if !binaryName.MatchString(binary) {
		return fmt.Errorf("invalid binary name %q", binary)
	}
	repository, err := source.Open(p.Module)
	if err != nil {
		return err
	}
	committed, err := repository.Time()
	if err != nil {
		return fmt.Errorf("time of the commit: %w", err)
	}
	if err := os.Mkdir(output, 0o755); err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "cli-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	files := cliFiles(output, binary)
	for _, platform := range sorted(files) {
		goos, goarch := split(platform)
		executable := filepath.Join(work, goos+"_"+goarch)
		// Checked: go/build. It selects the files of a package but neither compiles nor links, that is only in cmd/go.
		// The limits keep the build within the memory of a hosted runner.
		if _, err := p.Run(ctx, Command{Directory: p.Module, Env: []string{"CGO_ENABLED=0", "GOOS=" + goos, "GOARCH=" + goarch, "GOMAXPROCS=2"}, Name: "go",
			Args: []string{"build", "-p=2", "-trimpath", "-buildvcs=false", "-ldflags=" + p.ldflags(), "-o", executable, target}}); err != nil {
			return fmt.Errorf("%s: %w", platform, err)
		}
		if err := pack(executable, binary, files[platform], committed); err != nil {
			return err
		}
	}
	return validateCLI(output, binary)
}

func pack(executable, name, path string, modified time.Time) (err error) {
	content, err := os.ReadFile(executable)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	compressed := gzip.NewWriter(file)
	archive := tar.NewWriter(compressed)
	if err := archive.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o755, Size: int64(len(content)), ModTime: modified, Uname: "root", Gname: "root"}); err != nil {
		return err
	}
	if _, err := archive.Write(content); err != nil {
		return err
	}
	return errors.Join(archive.Close(), compressed.Close())
}

// validateCLI checks archives without unpacking them: the exact files, each with one executable.
func validateCLI(directory, binary string) error {
	if !binaryName.MatchString(binary) {
		return fmt.Errorf("invalid binary name %q", binary)
	}
	files := cliFiles(directory, binary)
	if err := exactly(directory, slices.Collect(maps.Values(files))); err != nil {
		return err
	}
	for _, platform := range sorted(files) {
		if err := unpack(files[platform], binary, io.Discard); err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(files[platform]), err)
		}
	}
	return nil
}

// unpack copies the only entry of an archive.
func unpack(path, binary string, to io.Writer) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > archiveLimit {
		return errors.New("not a file of a valid size")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	archive := tar.NewReader(compressed)
	entry, err := archive.Next()
	if err != nil {
		return err
	}
	if entry.Name != binary || entry.Typeflag != tar.TypeReg || entry.Mode&0o111 == 0 || entry.Size <= 0 || entry.Size > binaryLimit {
		return errors.New("expected one executable")
	}
	if _, err := io.Copy(to, archive); err != nil {
		return err
	}
	if _, err := archive.Next(); !errors.Is(err, io.EOF) {
		return errors.New("expected nothing after the executable")
	}
	return nil
}

// SmokeCLI starts the tool of this machine.
func (p Product) SmokeCLI(ctx context.Context, directory, binary string) error {
	if err := errors.Join(p.validate(false), validateCLI(directory, binary)); err != nil {
		return err
	}
	archive, found := cliFiles(directory, binary)[native()]
	if !found {
		return fmt.Errorf("there is no archive for %s", native())
	}
	work, err := os.MkdirTemp("", "cli-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	executable := filepath.Join(work, binary)
	file, err := os.OpenFile(executable, os.O_WRONLY|os.O_CREATE, 0o755)
	if err != nil {
		return err
	}
	if err := errors.Join(unpack(archive, binary, file), file.Close()); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if p.Version == "" {
		_, err := p.Run(ctx, Command{Name: executable, Args: []string{"--version"}})
		return err
	}
	output, err := p.Run(ctx, Command{Name: executable, Args: []string{"--build-info"}})
	if err != nil {
		return err
	}
	return p.checkInfo(output, binary)
}

// PublishCLI stores the archives without a tag.
func (p Product) PublishCLI(ctx context.Context, registry Publisher, directory, binary string) (map[string]string, error) {
	if err := errors.Join(p.validate(true), validateCLI(directory, binary)); err != nil {
		return nil, err
	}
	return p.publish(ctx, registry, record.GoCLI, "cli",
		Index{FileType: "application/vnd.mise.tool.v1", MediaType: "application/gzip", Files: cliFiles(directory, binary)})
}
