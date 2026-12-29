package stack

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/sphr2k/ci/internal/record"
)

const minimum = "00000000000000000000000000000000000000aa"

// shelf holds one published release.
type shelf struct {
	t       *testing.T
	release record.Release
	digest  string
	main    map[string]history
	err     error
}

func (s *shelf) PullRecord(_ context.Context, repository, digest string) ([]byte, error) {
	if repository != "ghcr.io/sphr2k/mcp-release" || digest != s.digest {
		return nil, errors.New("not found")
	}
	return s.release.Encode()
}

func (s *shelf) VerifyRecord(_ context.Context, release record.Release, digest string) error {
	if digest != s.digest || release.Source != s.release.Source {
		s.t.Error("checked another release")
	}
	return s.err
}

func (s *shelf) History(repository string) (History, error) {
	if s.main[repository] == nil {
		return nil, errors.New("unknown repository " + repository)
	}
	return s.main[repository], nil
}

// history is the main branch of a repository, newest commit last.
type history []string

func (h history) Main(context.Context) (string, error) {
	if len(h) == 0 {
		return "", errors.New("main has to be protected")
	}
	return h[len(h)-1], nil
}

func (h history) Ancestor(_ context.Context, older, newer string) (bool, error) {
	i, j := slices.Index(h, older), slices.Index(h, newer)
	return i >= 0 && i < j, nil
}

func TestOnMain(t *testing.T) {
	s := &shelf{main: map[string]history{"o/r": {"1", "2", "3"}, "o/open": {}}}
	for _, test := range []struct {
		commit, oldest string
		want           bool
	}{{"3", "", true}, {"1", "", true}, {"fork", "", false}, {"2", "2", true}, {"2", "1", true}, {"3", "2", true}, {"1", "2", false}, {"3", "fork", false}, {"fork", "1", false}} {
		if got, err := onMain(t.Context(), s, "o/r", test.commit, test.oldest); err != nil || got != test.want {
			t.Errorf("%s, not before %q: got %t, %v", test.commit, test.oldest, got, err)
		}
	}
	for _, repository := range []string{"o/open", "o/unknown"} {
		if got, err := onMain(t.Context(), s, repository, "1", ""); err == nil || got {
			t.Errorf("%s: got %t, %v", repository, got, err)
		}
	}
}

func published(t *testing.T) *shelf {
	t.Helper()
	data, err := os.ReadFile("../record/testdata/mcp-v0.4.0.json")
	if err != nil {
		t.Fatal(err)
	}
	release, err := record.Decode(data, "sphr2k/mcp")
	if err != nil {
		t.Fatal(err)
	}
	digest, err := record.Digest(data)
	if err != nil {
		t.Fatal(err)
	}
	return &shelf{t: t, release: release, digest: digest,
		main: map[string]history{shared: {minimum, release.Signer.Revision, "tip"}, release.Repository: {release.Source, "tip"}}}
}

func file(text string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(text)} }

// deployment has a portal with all components of the release but the last one, which has a stack of its own.
func deploymentOf(s *shelf) (fstest.MapFS, []string) {
	names := sortedNames(s.release)
	last := len(names) - 1
	portal := "servers:\n  - id: remote\n    deployment: external\n"
	for _, name := range names[:last-1] {
		portal += "  - id: " + name + "\n    deployment: managed\n"
	}
	portal += "workers:\n  - id: " + names[last-1] + "\n"
	pin := `{"artifact":"ghcr.io/sphr2k/mcp-release:main@` + s.digest + `"}`
	return fstest.MapFS{
		"delivery/ci-minimum-revision":                file(minimum + "\n"),
		"stacks/gateway/release-pin.json":             file(pin),
		"stacks/gateway/stack.json":                   file(`{"portalConfig":"config/portal.yaml"}`),
		"stacks/gateway/config/portal.yaml":           file(portal),
		"stacks/" + names[last] + "/release-pin.json": file(pin),
		"stacks/plain/tofu/main.tf":                   file(""),
		"stacks/other/release-pin.json":               file(`{"artifact":"ghcr.io/sphr2k/mcp-release:other-main@` + s.digest + `"}`),
	}, names
}

func sortedNames(release record.Release) (names []string) {
	for name := range release.Artifacts {
		names = append(names, name)
	}
	// Any order will do, as long as it is the same one.
	for i := range names {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	return names
}

func TestPinned(t *testing.T) {
	s := published(t)
	root, names := deploymentOf(s)
	want := map[string]string{}
	for name, artifact := range s.release.Artifacts {
		want[name] = artifact.Repository + "@" + artifact.Digest
	}
	for _, name := range []string{"gateway", names[len(names)-1]} {
		if got, err := pinned(t.Context(), s, root, name); err != nil || !maps.Equal(got, want) {
			t.Errorf("%s: got %v, %v", name, got, err)
		}
	}
	if got, err := pinned(t.Context(), s, root, "plain"); got != nil || err != nil {
		t.Errorf("a stack without a pin: got %v, %v", got, err)
	}
}

func TestPinnedRefuses(t *testing.T) {
	for name, test := range map[string]struct {
		change func(s *shelf, root fstest.MapFS, names []string)
		want   string
	}{
		"component without a stack": {func(_ *shelf, root fstest.MapFS, names []string) {
			delete(root, "stacks/"+names[len(names)-1]+"/release-pin.json")
		}, "no stack declares"},
		"missing component": {func(_ *shelf, root fstest.MapFS, _ []string) {
			root["stacks/gateway/config/portal.yaml"].Data = append(root["stacks/gateway/config/portal.yaml"].Data, "    containerImage: new\n"...)
		}, "the release lacks new"},
		"stack of another channel": {func(s *shelf, root fstest.MapFS, names []string) {
			root["stacks/"+names[len(names)-1]+"/release-pin.json"] = file(`{"artifact":"ghcr.io/sphr2k/mcp-release:other-main@` + s.digest + `"}`)
		}, "no stack declares"},
		"old builder": {func(s *shelf, _ fstest.MapFS, names []string) {
			artifact := s.release.Artifacts[names[0]]
			artifact.Signer.Revision = strings.Repeat("b", 40)
			s.release.Artifacts[names[0]] = artifact
			s.main[shared] = append(history{artifact.Signer.Revision}, s.main[shared]...)
		}, "older than"},
		"signature": {func(s *shelf, _ fstest.MapFS, _ []string) { s.err = errors.New("not signed") }, "not signed"},
		"old revision": {func(s *shelf, _ fstest.MapFS, _ []string) {
			s.main[shared] = history{s.release.Signer.Revision, minimum}
		}, "older than"},
		"commit of a fork": {func(s *shelf, _ fstest.MapFS, _ []string) { s.main["sphr2k/mcp"] = history{"tip"} }, "not on main of sphr2k/mcp"},
		"no minimum":       {func(_ *shelf, root fstest.MapFS, _ []string) { delete(root, "delivery/ci-minimum-revision") }, "ci-minimum-revision"},
		"invalid minimum":  {func(_ *shelf, root fstest.MapFS, _ []string) { root["delivery/ci-minimum-revision"] = file("main") }, "names no commit"},
		"tag alone": {func(_ *shelf, root fstest.MapFS, _ []string) {
			root["stacks/gateway/release-pin.json"] = file(`{"artifact":"ghcr.io/sphr2k/mcp-release:main"}`)
		}, "names no release"},
		"more fields": {func(_ *shelf, root fstest.MapFS, _ []string) {
			root["stacks/gateway/release-pin.json"] = file(`{"artifact":"","x":1}`)
		}, "unknown field"},
		"another digest": {func(_ *shelf, root fstest.MapFS, _ []string) {
			root["stacks/gateway/release-pin.json"] = file(`{"artifact":"ghcr.io/sphr2k/mcp-release:main@sha256:` + strings.Repeat("0", 64) + `"}`)
		}, "not found"},
		"empty portal": {func(_ *shelf, root fstest.MapFS, _ []string) {
			root["stacks/gateway/config/portal.yaml"] = file("servers: []")
		}, "declares nothing"},
	} {
		s := published(t)
		root, names := deploymentOf(s)
		test.change(s, root, names)
		if got, err := pinned(t.Context(), s, root, "gateway"); err == nil || got != nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: got %v, %v", name, got, err)
		}
	}
}
