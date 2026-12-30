package build

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestGoCache(t *testing.T) {
	t.Chdir(t.TempDir())
	files(t, "source", "app/go.mod", "module a\n", "app/go.sum", "b\n", "plain/go.mod", "module a\n")
	if err := os.Mkdir("source/none", 0o755); err != nil {
		t.Fatal(err)
	}
	answer := `{"GOVERSION":"go1.27.5","GOMODCACHE":"/home/x/go/pkg/mod","GOCACHE":"/home/x/.cache/go-build"}`
	var ran Command
	run := func(_ context.Context, c Command) ([]byte, error) {
		ran = c
		return []byte(answer), nil
	}
	// The digests are from: sha256sum go.mod go.sum | sha256sum
	for directory, digest := range map[string]string{
		"source/app":     "25438150322ab4af7f998cd0153b067b9282fec9a61d0f4898012e023b0545b4",
		"source/./plain": "208c074e77fcdb789de06f1acf229ea6858e5cc59a5074b5e4fbf9fae00569b5",
	} {
		cache, err := GoCache(t.Context(), run, directory)
		var out bytes.Buffer
		if err := errors.Join(err, cache.Outputs(&out)); err != nil {
			t.Fatal(err)
		}
		if want := "version=go1.27.5\nmodules=/home/x/go/pkg/mod\nbuild=/home/x/.cache/go-build\ndependencies=" + digest + "\n"; out.String() != want {
			t.Errorf("%s: got %s, want %s", directory, &out, want)
		}
		if ran.Directory != directory {
			t.Errorf("asked in %s", ran.Directory)
		}
	}
	for _, directory := range []string{"", "/source/app", "source/../source/app", "source/a b", "source/none", "source/missing"} {
		if _, err := GoCache(t.Context(), run, directory); err == nil {
			t.Errorf("accepted %q", directory)
		}
	}
	answer = `{"GOVERSION":"go1.27.5"}`
	if _, err := GoCache(t.Context(), run, "source/app"); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Error(err)
	}
	// The real command has these names.
	if _, err := GoCache(t.Context(), Exec(t.Output()), "source/app"); err != nil {
		t.Error(err)
	}
}
