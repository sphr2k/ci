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
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/gittest"
)

// files writes files below a directory.
func files(t *testing.T, directory string, pairs ...string) {
	t.Helper()
	for i := 0; i < len(pairs); i += 2 {
		path := filepath.Join(directory, pairs[i])
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(pairs[i+1]), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
}

func entries(t *testing.T, path string) map[string]string {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := gzip.NewReader(bytes.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	result := map[string]string{}
	for archive := tar.NewReader(compressed); ; {
		entry, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return result
		}
		if err != nil {
			t.Fatal(err)
		}
		content, _ := io.ReadAll(archive)
		if entry.Typeflag == tar.TypeReg {
			result[entry.Name] = string(content)
		}
	}
}

const (
	output = ".cloudflare/output/v1/"
	code   = output + "workers/default/"
)

func worker(manifest string) string {
	return `{"name":"demo","env":{"TOKEN":{"type":"secret"}},"compatibility":{"big":12345678901234567890},"manifest":` + manifest + `}`
}

// tools stands for mise and syft. Build writes what the caller's tools would.
func tools(t *testing.T, build func(directory string), sbom string, commands *[]Command) Runner {
	run := Exec(t.Output())
	return func(ctx context.Context, c Command) ([]byte, error) {
		*commands = append(*commands, c)
		switch c.Name {
		case "mise":
			if !slices.Contains(c.Args, "install") {
				build(c.Directory)
			}
			return nil, nil
		case "syft":
			scan := strings.TrimPrefix(c.Args[1], "dir:")
			for _, path := range []string{"input/lock", "bundle"} {
				if _, err := os.Stat(filepath.Join(scan, path)); err != nil {
					return nil, err
				}
			}
			return []byte(strings.ReplaceAll(sbom, "SCAN", scan)), nil
		}
		return run(ctx, c)
	}
}

func TestWorkerPackage(t *testing.T) {
	repo := gittest.New(t)
	commit := repo.Commit("feat: a", gittest.Files("workers/demo/lock", "x", "workers/demo/cloudflare.config.ts", ""))
	var commands []Command
	p := Product{Module: repo.Directory, Commit: commit, Run: tools(t, func(directory string) {
		files(t, directory, output+"config.json", "{}", code+"worker.config.json", worker(`{"type":"partial","mainModule":"index.js"}`),
			code+"bundle/index.js", "code", code+"bundle/index.js.map", "map", code+"bundle/lib/a.wasm", "wasm", code+"bundle/.vite/m.json", "{}",
			code+"assets/index.html", "page", code+"assets/app.js.map", "map", code+"assets/.vite/m.json", "{}")
	}, `{"spdxVersion":"SPDX-2.3","packages":[{"sourceInfo":"from SCAN/input/lock, /bundle/x"}]}`, &commands)}
	item, directory := Package{"demo", "worker", "workers/demo"}, filepath.Join(t.TempDir(), "out")
	if err := p.Package(t.Context(), item, directory, true); err != nil {
		t.Fatal(err)
	}
	got := entries(t, item.Archive(directory))
	if names := slices.Sorted(maps.Keys(got)); !slices.Equal(names, []string{output + "config.json", code + "assets/index.html", code + "bundle/index.js", code + "bundle/lib/a.wasm", code + "worker.config.json"}) {
		t.Errorf("got %q", names)
	}
	want := `{"compatibility":{"big":12345678901234567890},"manifest":{"mainModule":"index.js","modules":{"index.js":{"type":"esm"},"lib/a.wasm":{"type":"wasm"}},"type":"complete"},"name":"demo"}`
	if got[code+"worker.config.json"] != want {
		t.Errorf("got %s", got[code+"worker.config.json"])
	}
	if document, err := os.ReadFile(item.SBOM(directory)); err != nil || !strings.Contains(string(document), `"from input/lock, bundle/x"`) {
		t.Errorf("got %s, %v", document, err)
	}
	if first := strings.Join(commands[0].Args, " "); first != "exec -- bun install --frozen-lockfile" || commands[0].Directory != filepath.Join(repo.Directory, "workers/demo") {
		t.Errorf("got %+v", commands[0])
	}
	// A pull request builds without an inventory, and the same files give the same bytes.
	again := filepath.Join(t.TempDir(), "out")
	if err := p.Package(t.Context(), item, again, false); err != nil {
		t.Fatal(err)
	}
	one, two := contents(t, directory), contents(t, again)
	if len(two) != 1 || one["demo.tar.gz"] != two["demo.tar.gz"] {
		t.Error("another package from the same files")
	}
}

func TestDataPackage(t *testing.T) {
	repo := gittest.New(t)
	commit := repo.Commit("feat: a", gittest.Files("lock", "x"))
	var commands []Command
	p := Product{Module: repo.Directory, Commit: commit, Run: tools(t, func(directory string) { files(t, directory, "dist/data/index.json", "[]") }, `{}`, &commands)}
	item, directory := Package{"index", "data", "."}, t.TempDir()
	if err := p.Package(t.Context(), item, directory, true); err != nil {
		t.Fatal(err)
	}
	if got := entries(t, item.Archive(directory)); !maps.Equal(got, map[string]string{"data/index.json": "[]"}) {
		t.Errorf("got %v", got)
	}
}

func TestPackageRefuses(t *testing.T) {
	complete := func(modules string) string {
		return worker(`{"type":"complete","mainModule":"index.js","modules":{` + modules + `}}`)
	}
	const index = `"index.js":{"type":"esm"}`
	for name, change := range map[string]func(directory string){
		"another Worker": func(d string) {
			files(t, d, code+"worker.config.json", strings.Replace(complete(index), "demo", "demo-staging", 1))
		},
		"new version":    func(d string) { files(t, d, ".cloudflare/output/v2/config.json", "{}") },
		"two Workers":    func(d string) { files(t, d, output+"workers/other/worker.config.json", "{}") },
		"no entry point": func(d string) { files(t, d, code+"worker.config.json", complete("")) },
		"missing module": func(d string) {
			files(t, d, code+"worker.config.json", complete(index+`,"other.js":{"type":"esm"}`))
		},
		"module outside": func(d string) {
			files(t, d, code+"worker.config.json", complete(index+`,"../../../../../../lock":{"type":"text"}`))
		},
		"linked asset": func(d string) {
			files(t, d, code+"assets/a", "")
			_ = os.Symlink("/etc/hosts", filepath.Join(d, code, "assets/b"))
		},
		"unknown module": func(d string) {
			files(t, d, code+"worker.config.json", worker(`{"type":"partial","mainModule":"index.js"}`), code+"bundle/a.node", "")
		},
	} {
		repo := gittest.New(t)
		commit := repo.Commit("feat: a", gittest.Files("lock", "x"))
		var commands []Command
		p := Product{Module: repo.Directory, Commit: commit, Run: tools(t, func(directory string) {
			files(t, directory, output+"config.json", "{}", code+"worker.config.json", complete(index), code+"bundle/index.js", "code")
			change(directory)
		}, "{}", &commands)}
		directory := t.TempDir()
		if err := p.Package(t.Context(), Package{"demo", "worker", "."}, directory, false); err == nil || len(contents(t, directory)) != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
	p := Product{Module: t.TempDir(), Run: tools(t, func(string) {}, "{}", new([]Command))}
	for _, item := range []Package{{"demo", "image", "."}, {"demo", "worker", "../x"}, {"../demo", "data", "."}, {"demo", "data", "."}} {
		if err := p.Package(t.Context(), item, t.TempDir(), false); err == nil {
			t.Errorf("built %+v", item)
		}
	}
}

func TestAnInventoryIsPublic(t *testing.T) {
	for text, want := range map[string]string{
		"/tmp/scan/input/lock": "input/lock", "/tmp/scan": "", "a, /bundle/x": "a, bundle/x", "https://example.com/a": "https://example.com/a",
		"pkg:npm/a@1": "pkg:npm/a@1", "either/or": "either/or",
		"see /home/runner/x": "", `C:\x`: "", "file:/x": "", "https://user:pw@example.com": "", "?api_key=1": "", "ghp_" + strings.Repeat("a", 36): "",
	} {
		got, err := public(map[string]any{"a": []any{text}}, "/tmp/scan")
		if refused := want == "" && text != "/tmp/scan"; refused != (err != nil) {
			t.Errorf("%q: %v", text, err)
		} else if !refused {
			if one, _ := json.Marshal(got); string(one) != string(must(json.Marshal(map[string]any{"a": []string{want}}))) {
				t.Errorf("%q: got %s", text, one)
			}
		}
	}
	if _, err := public(map[string]any{"/home/x": 1}, "/tmp/scan"); err == nil {
		t.Error("accepted a path as a key")
	}
}

func must(text []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return text
}

func TestBundle(t *testing.T) {
	directory := t.TempDir()
	if err := os.Mkdir(filepath.Join(directory, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := bundle(directory); err == nil {
		t.Error("packed nothing")
	}
	files(t, directory, "bin/run", "x", "data", "y")
	if err := os.Chmod(filepath.Join(directory, "bin/run"), 0o700); err != nil {
		t.Fatal(err)
	}
	text, err := bundle(directory)
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := gzip.NewReader(bytes.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for archive := tar.NewReader(compressed); ; {
		entry, err := archive.Next()
		if err != nil {
			break
		}
		got = append(got, fmt.Sprintf("%s %o %d", entry.Name, entry.Mode, entry.ModTime.Unix()))
	}
	if want := []string{"bin/ 755 0", "bin/run 755 0", "data 644 0", "empty/ 755 0"}; !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}
