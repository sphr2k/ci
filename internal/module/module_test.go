package module

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/google/go-github/v94/github"

	"github.com/sphr2k/ci/internal/gittest"
	"github.com/sphr2k/ci/internal/source"
)

// release runs once against a GitHub with these tags and returns what it sends there, by path.
func release(t *testing.T, clone *gittest.Repository, commit string, tags map[string]string) (map[string]any, error) {
	t.Helper()
	sent := map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/repos/sphr2k/ci/")
		switch {
		case r.Method == http.MethodPost:
			var body any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			sent[path] = body
			if path == "releases" {
				_, _ = fmt.Fprint(w, `{}`)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		case path == "tags":
			var list []map[string]any
			for name, commit := range tags {
				list = append(list, map[string]any{"name": name, "commit": map[string]string{"sha": commit}})
			}
			if err := json.NewEncoder(w).Encode(list); err != nil {
				t.Error(err)
			}
		case path == "releases":
			_, _ = fmt.Fprint(w, `[]`)
		default:
			_, _ = fmt.Fprint(w, `{"protected":true}`)
		}
	}))
	defer server.Close()
	client, err := github.NewClient(github.WithURLs(&server.URL, nil))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := source.Open(clone.Directory)
	if err != nil {
		t.Fatal(err)
	}
	return sent, Release(t.Context(), client, opened, commit, "evidence", io.Discard)
}

func TestRelease(t *testing.T) {
	const dispatch = "actions/workflows/updates.yml/dispatches"
	started := map[string]any{"ref": "main", "inputs": map[string]any{"all": "true"}}
	clone := gittest.New(t)
	commit := func(title, file string) string { return clone.Commit(title+"\n\nbody", gittest.Files(file, title)) }
	first := commit("feat: start", "evidence/a.go")
	tests := commit("feat: test more", "evidence/a_test.go")
	other := commit("feat!: change cictl", "internal/a.go")
	fixture := commit("fix: replace a fixture", "evidence/evidencetest/testdata/a.json")
	feature := commit("feat: verify more (#2)", "evidence/a.go")
	last := commit("docs: explain", "evidence/README.md")
	old := map[string]string{"evidence/v0.1.9": first, "evidence/v0.1.10": first, "mise-oci/v1.0.0": other, "v3.0.0": other}
	with := func(tag, commit string) map[string]string {
		return map[string]string{"evidence/v0.1.10": first, tag: commit}
	}
	for name, test := range map[string]struct {
		commit    string
		tags      map[string]string
		tag, body string
		started   bool
	}{
		"only tests":                       {tests, old, "", "", false},
		"another part of the repository":   {other, old, "", "", false},
		"embedded test data for importers": {fixture, old, "evidence/v0.1.11", "- fix: replace a fixture", true},
		"feature, from a later commit":     {last, old, "evidence/v0.2.0", "- fix: replace a fixture\n- feat: verify more (#2)", true},
		"after a quick first merge":        {feature, with("evidence/v0.1.11", fixture), "evidence/v0.2.0", "- feat: verify more (#2)", true},
		"rerun of a release":               {feature, with("evidence/v0.2.0", feature), "", "", true},
		"rerun after a newer release":      {fixture, with("evidence/v0.2.0", feature), "", "", false},
	} {
		want := map[string]any{}
		if test.tag != "" {
			want["releases"] = map[string]any{"tag_name": test.tag, "target_commitish": test.commit, "name": test.tag, "body": test.body, "make_latest": "false"}
		}
		if test.started {
			want[dispatch] = started
		}
		if sent, err := release(t, clone, test.commit, test.tags); err != nil || !reflect.DeepEqual(sent, want) {
			t.Errorf("%s: sent %v, %v", name, sent, err)
		}
	}
	if sent, err := release(t, clone, last, map[string]string{"mise-oci/v1.0.0": first}); err == nil || len(sent) != 0 {
		t.Errorf("without a version: sent %v, %v", sent, err)
	}
}
