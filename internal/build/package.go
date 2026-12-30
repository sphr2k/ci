package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Package is a directory of files that is published as one opaque layer: the build output of a Worker, or data.
type Package struct {
	// Name is the artifact, Kind is worker or data. Path is its directory in the repository.
	Name, Kind, Path string
}

const (
	packageLimit = 512 << 20
	workerOutput = ".cloudflare/output"
)

// Types of the artifacts. The delivery stacks read them.
var packageTypes = map[string]string{"worker": "application/vnd.mcp-gateway.worker-build-output.v1", "data": "application/vnd.sphr2k.data.v1"}

// ArtifactType is empty for an unknown kind.
func (p Package) ArtifactType() string { return packageTypes[p.Kind] }

// Archive and SBOM are the files of a built package in a directory.
func (p Package) Archive(directory string) string { return filepath.Join(directory, p.Name+".tar.gz") }

// SBOM is the inventory of the package.
func (p Package) SBOM(directory string) string { return filepath.Join(directory, p.Name+".spdx.json") }

// Package builds one package with the tools of the caller, and writes its archive. With an inventory, it also writes that.
func (p Product) Package(ctx context.Context, item Package, output string, inventory bool) error {
	if item.ArtifactType() == "" || !filepath.IsLocal(item.Path) || !binaryName.MatchString(item.Name) {
		return fmt.Errorf("cannot build %+v", item)
	}
	source := filepath.Join(p.Module, item.Path)
	work, err := os.MkdirTemp("", "package-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	payload := filepath.Join(source, "dist")
	commands := [][]string{{"run", "build"}}
	if item.Kind == "worker" {
		payload = filepath.Join(work, "payload")
		commands = [][]string{{"exec", "--", "bun", "install", "--frozen-lockfile"}, {"exec", "--", "bunx", "cf", "build", "--mode", "production"}}
	}
	for _, args := range commands {
		if _, err := p.Run(ctx, Command{Directory: source, Name: "mise", Args: args}); err != nil {
			return err
		}
	}
	if item.Kind == "worker" {
		if err := stage(source, payload, item.Name); err != nil {
			return err
		}
	}
	archive, err := bundle(payload)
	if err != nil {
		return err
	}
	if err := errors.Join(os.MkdirAll(output, 0o755), os.WriteFile(item.Archive(output), archive, 0o600)); err != nil || !inventory {
		return err
	}
	document, err := p.inventory(ctx, item, payload, filepath.Join(work, "scan"))
	if err != nil {
		return fmt.Errorf("inventory: %w", err)
	}
	return os.WriteFile(item.SBOM(output), document, 0o600)
}

// stage copies the code, the assets and a complete manifest of a Worker. It leaves out source maps, build metadata,
// bindings and containers: the delivery stack owns those.
func stage(source, target, name string) error {
	root := filepath.Join(source, workerOutput)
	versions, err := names(root)
	if err != nil {
		return err
	}
	// Versions of the build output that sphr2k/cloud can deploy.
	if len(versions) != 1 || versions[0] != "v0" && versions[0] != "v1" {
		return fmt.Errorf("unsupported build output %q", versions)
	}
	from, to := filepath.Join(root, versions[0]), filepath.Join(target, workerOutput, versions[0])
	if workers, err := names(filepath.Join(from, "workers")); err != nil || !slices.Equal(workers, []string{"default"}) {
		return errors.Join(err, fmt.Errorf("expected one Worker, found %q", workers))
	}
	text, err := os.ReadFile(filepath.Join(from, "workers/default/worker.config.json"))
	if err != nil {
		return err
	}
	var config map[string]json.RawMessage
	var described struct {
		Name     string
		Manifest struct {
			Type       string
			MainModule string
			Modules    map[string]map[string]any
		}
	}
	if err := errors.Join(json.Unmarshal(text, &config), json.Unmarshal(text, &described)); err != nil {
		return err
	}
	if described.Name != name {
		return fmt.Errorf("expected the production build of %s, found %q", name, described.Name)
	}
	worker := filepath.Join(from, "workers/default")
	modules := described.Manifest.Modules
	if described.Manifest.Type != "complete" {
		if modules, err = listed(filepath.Join(worker, "bundle")); err != nil {
			return err
		}
	}
	for module, properties := range modules {
		if properties["type"] == "sourcemap" {
			delete(modules, module)
			continue
		}
		if !filepath.IsLocal(module) {
			return fmt.Errorf("invalid module %q", module)
		}
		if err := place(filepath.Join(worker, "bundle", module), filepath.Join(to, "workers/default/bundle", module)); err != nil {
			return err
		}
	}
	if modules[described.Manifest.MainModule] == nil {
		return errors.New("the entry point of the Worker is missing")
	}
	delete(config, "env")
	if config["manifest"], err = json.Marshal(map[string]any{"type": "complete", "mainModule": described.Manifest.MainModule, "modules": modules}); err != nil {
		return err
	}
	if text, err = json.Marshal(config); err != nil {
		return err
	}
	if err := errors.Join(os.WriteFile(filepath.Join(to, "workers/default/worker.config.json"), text, 0o600),
		place(filepath.Join(from, "config.json"), filepath.Join(to, "config.json"))); err != nil {
		return err
	}
	assets := filepath.Join(worker, "assets")
	if _, err := os.Stat(assets); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(assets, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir() && entry.Name() == ".vite":
			return filepath.SkipDir
		case entry.IsDir() || strings.HasSuffix(path, ".map"):
			return nil
		}
		relative, err := filepath.Rel(worker, path)
		if err != nil {
			return err
		}
		return place(path, filepath.Join(to, "workers/default", relative))
	})
}

func names(directory string) (result []string, err error) {
	entries, err := os.ReadDir(directory)
	for _, entry := range entries {
		result = append(result, entry.Name())
	}
	return result, err
}

var moduleTypes = map[string]string{".js": "esm", ".mjs": "esm", ".wasm": "wasm"}

// listed describes the modules that Vite leaves out of the manifest.
func listed(directory string) (map[string]map[string]any, error) {
	result := map[string]map[string]any{}
	return result, filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			if err == nil && entry.Name() == ".vite" {
				return filepath.SkipDir
			}
			return err
		}
		module, err := filepath.Rel(directory, path)
		if err != nil || filepath.Ext(path) == ".map" {
			return err
		}
		kind := moduleTypes[filepath.Ext(path)]
		if kind == "" {
			return fmt.Errorf("unsupported module %s", module)
		}
		result[filepath.ToSlash(module)] = map[string]any{"type": kind}
		return nil
	})
}

func place(from, to string) error {
	info, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", from)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	return duplicate(from, to)
}

// bundle packs a directory. The same files always give the same bytes.
func bundle(directory string) ([]byte, error) {
	var text bytes.Buffer
	compressed := gzip.NewWriter(&text)
	archive := tar.NewWriter(compressed)
	files := 0
	// WalkDir is sorted.
	if err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == directory {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		name, err := filepath.Rel(directory, path)
		if err != nil {
			return err
		}
		header := &tar.Header{Typeflag: tar.TypeDir, Name: filepath.ToSlash(name) + "/", Mode: 0o755, ModTime: time.Unix(0, 0)}
		if entry.IsDir() {
			return archive.WriteHeader(header)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", name)
		}
		files++
		header.Typeflag, header.Name, header.Size = tar.TypeReg, filepath.ToSlash(name), info.Size()
		if info.Mode()&0o111 == 0 {
			header.Mode = 0o644
		}
		if err := archive.WriteHeader(header); err != nil {
			return err
		}
		content, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = content.Close() }()
		_, err = io.Copy(archive, content)
		return err
	}); err != nil {
		return nil, err
	}
	if err := errors.Join(archive.Close(), compressed.Close()); err != nil {
		return nil, err
	}
	if files == 0 || text.Len() > packageLimit {
		return nil, errors.New("the package is empty or too large")
	}
	return text.Bytes(), nil
}

// inventory lists the packages in the payload and in the tracked files of its source, such as the lockfile.
func (p Product) inventory(ctx context.Context, item Package, payload, scan string) ([]byte, error) {
	tree := p.Commit
	if item.Path != "." {
		tree += ":" + filepath.ToSlash(item.Path)
	}
	tracked, err := p.Run(ctx, Command{Directory: p.Module, Name: "git", Args: []string{"archive", "--format=tar", tree}})
	if err != nil {
		return nil, err
	}
	home := scan + "-home"
	if err := errors.Join(os.MkdirAll(home, 0o755), os.MkdirAll(filepath.Join(scan, "input"), 0o755), extract(tracked, filepath.Join(scan, "input")),
		os.CopyFS(filepath.Join(scan, "bundle"), os.DirFS(payload))); err != nil {
		return nil, err
	}
	// Syft gets no configuration of the runner. The tools that build a Worker are development dependencies.
	output, err := p.Run(ctx, Command{Directory: home, Env: []string{"SYFT_JAVASCRIPT_INCLUDE_DEV_DEPENDENCIES=true"}, Name: "syft",
		Args: []string{"scan", "dir:" + scan, "--source-name", item.Name, "--source-version", p.Commit, "--output", "spdx-json"}})
	if err != nil {
		return nil, err
	}
	var document any
	if err := json.Unmarshal(output, &document); err != nil {
		return nil, err
	}
	if document, err = public(document, scan); err != nil {
		return nil, err
	}
	return json.Marshal(document)
}

func extract(text []byte, directory string) error {
	archive := tar.NewReader(bytes.NewReader(text))
	for {
		entry, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		// Links and directories hold no packages of their own.
		if entry.Typeflag != tar.TypeReg {
			continue
		}
		if !filepath.IsLocal(entry.Name) {
			return fmt.Errorf("invalid file %q", entry.Name)
		}
		path := filepath.Join(directory, entry.Name)
		content, err := io.ReadAll(archive)
		if err != nil {
			return err
		}
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, content, 0o600)); err != nil {
			return err
		}
	}
}

var (
	scanned      = regexp.MustCompile(`(^|[\s,])/((?:input|bundle)/)`)
	absolutePath = regexp.MustCompile(`(?:^|[\s'",(])(?:/[A-Za-z0-9._-]|[A-Za-z]:[\\/]|file:/)`)
	credential   = regexp.MustCompile(`(?i)-----BEGIN [^-]*PRIVATE KEY-----|https?://[^/\s]*@|` +
		`[?&](?:access_token|api_key|password|signature|secret)=|` +
		`\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{64,}|(?:AKIA|ASIA)[A-Z0-9]{16})`)
)

// public removes the scan directory from an inventory. It refuses any other local path and credentials, because the
// inventory is published.
func public(value any, scan string) (any, error) {
	switch value := value.(type) {
	case map[string]any:
		result := make(map[string]any, len(value))
		for key, item := range value {
			name, err := public(key, scan)
			if err != nil {
				return nil, err
			}
			if result[name.(string)], err = public(item, scan); err != nil {
				return nil, err
			}
		}
		return result, nil
	case []any:
		result := make([]any, len(value))
		for n, item := range value {
			var err error
			if result[n], err = public(item, scan); err != nil {
				return nil, err
			}
		}
		return result, nil
	case string:
		text := scanned.ReplaceAllString(strings.ReplaceAll(strings.ReplaceAll(value, scan+"/", ""), scan, ""), "$1$2")
		if absolutePath.MatchString(text) || credential.MatchString(text) {
			return nil, errors.New("it contains a local path or a credential")
		}
		return text, nil
	}
	return value, nil
}
