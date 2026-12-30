package hub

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

	"github.com/sphr2k/ci/internal/release"
)

// start serves fixed answers by method and path and records what is sent.
func start(t *testing.T, answers map[string]string) (*Client, map[string]map[string]any) {
	t.Helper()
	sent := map[string]map[string]any{}
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/repos/sphr2k/app/")
		if page := r.URL.Query().Get("page"); page != "" && page != "1" {
			key += "?page=" + page
		} else if _, more := answers[key+"?page=2"]; more {
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=2>; rel="next"`, server.URL, r.URL.Path))
		}
		if body, _ := io.ReadAll(r.Body); len(body) > 0 {
			var value map[string]any
			if err := json.Unmarshal(body, &value); err != nil {
				t.Error(err)
			}
			sent[key] = value
		}
		answer, found := answers[key]
		if !found {
			w.WriteHeader(http.StatusForbidden)
			answer = `{}`
		}
		_, _ = fmt.Fprint(w, answer)
	}))
	t.Cleanup(server.Close)
	api, err := github.NewClient(github.WithURLs(&server.URL, nil))
	if err != nil {
		t.Fatal(err)
	}
	client, err := New(api, "sphr2k/app")
	if err != nil {
		t.Fatal(err)
	}
	return client, sent
}

func TestMainHasToBeProtected(t *testing.T) {
	for answer, want := range map[string]string{
		`{"commit":{"sha":"a"},"protected":true}`:  "a",
		`{"commit":{"sha":"a"},"protected":false}`: "",
		`{"protected":true}`:                       "",
	} {
		client, _ := start(t, map[string]string{"GET branches/main": answer})
		if got, err := client.Main(t.Context()); got != want || (err == nil) != (want != "") {
			t.Errorf("%s: got %q, %v", answer, got, err)
		}
	}
}

func TestAncestor(t *testing.T) {
	for answer, want := range map[string]bool{
		`{"status":"ahead","merge_base_commit":{"sha":"a"}}`:     true,
		`{"status":"identical","merge_base_commit":{"sha":"a"}}`: false,
		`{"status":"behind","merge_base_commit":{"sha":"b"}}`:    false,
		`{"status":"diverged","merge_base_commit":{"sha":"c"}}`:  false,
		`{"status":"ahead","merge_base_commit":{"sha":"c"}}`:     false,
	} {
		client, _ := start(t, map[string]string{"GET compare/a...b": answer})
		if got, err := client.Ancestor(t.Context(), "a", "b"); got != want || err != nil {
			t.Errorf("%s: got %t, %v", answer, got, err)
		}
	}
}

func TestFind(t *testing.T) {
	client, _ := start(t, map[string]string{
		"GET releases": `[{"id":1,"tag_name":"v0.10.0"},{"id":2,"tag_name":"v0.3.0"}]`,
		"GET releases?page=2": `[{"id":3,"tag_name":"v0.1.0","target_commitish":"a","body":"text","draft":true,"prerelease":true,"immutable":true,"assets":[{"id":1}]},
			{"id":4,"tag_name":"v0.3.0"}]`,
	})
	want := release.Reservation{ID: 3, Tag: "v0.1.0", Commit: "a", Body: "text", Draft: true, Prerelease: true, Immutable: true, Assets: 1}
	if got, err := client.Find(t.Context(), "v0.1.0"); err != nil || got == nil || *got != want {
		t.Errorf("got %+v, %v", got, err)
	}
	if got, err := client.Find(t.Context(), "v0.2.0"); err != nil || got != nil {
		t.Errorf("a missing release: got %+v, %v", got, err)
	}
	if _, err := client.Find(t.Context(), "v0.3.0"); err == nil {
		t.Error("accepted two releases of one tag")
	}
}

func TestTagCommit(t *testing.T) {
	client, _ := start(t, map[string]string{
		"GET git/matching-refs/tags/app/v0.1": `[{"ref":"refs/tags/app/v0.1.0","object":{"type":"commit","sha":"a"}}]`,
		"GET git/matching-refs/tags/app/v0.1.1": `[{"ref":"refs/tags/app/v0.1.10","object":{"type":"commit","sha":"a"}},
			{"ref":"refs/tags/app/v0.1.1","object":{"type":"commit","sha":"b"}}]`,
		"GET git/matching-refs/tags/v0.2.0": `[{"ref":"refs/tags/v0.2.0","object":{"type":"tag","sha":"c"}}]`,
	})
	for tag, want := range map[string]string{"app/v0.1": "", "app/v0.1.1": "b"} {
		if got, err := client.TagCommit(t.Context(), tag); got != want || err != nil {
			t.Errorf("%s: got %q, %v", tag, got, err)
		}
	}
	if _, err := client.TagCommit(t.Context(), "v0.2.0"); err == nil {
		t.Error("accepted an annotated tag")
	}
}

func TestWrites(t *testing.T) {
	client, sent := start(t, map[string]string{
		"POST releases":    `{"id":7,"tag_name":"v0.1.0","target_commitish":"a","draft":true}`,
		"PATCH releases/7": `{}`,
		"POST git/refs":    `{}`,
	})
	created, err := client.CreateDraft(t.Context(), release.Reservation{Tag: "v0.1.0", Commit: "a", Body: "text"})
	if want := (release.Reservation{ID: 7, Tag: "v0.1.0", Commit: "a", Draft: true}); err != nil || created != want {
		t.Errorf("got %+v, %v", created, err)
	}
	if err := client.Publish(t.Context(), 7, "final", false); err != nil {
		t.Error(err)
	}
	if err := client.CreateTag(t.Context(), "app/v0.1.0", "a"); err != nil {
		t.Error(err)
	}
	want := map[string]map[string]any{
		"POST releases":    {"tag_name": "v0.1.0", "target_commitish": "a", "name": "v0.1.0", "body": "text", "draft": true, "prerelease": false},
		"PATCH releases/7": {"draft": false, "body": "final", "make_latest": "false"},
		"POST git/refs":    {"ref": "refs/tags/app/v0.1.0", "sha": "a"},
	}
	if !reflect.DeepEqual(sent, want) {
		t.Errorf("sent %v", sent)
	}
}

func TestAFailedRequestIsAnError(t *testing.T) {
	client, _ := start(t, nil)
	for name, call := range map[string]func() error{
		"main":     func() error { _, err := client.Main(t.Context()); return err },
		"ancestor": func() error { _, err := client.Ancestor(t.Context(), "a", "b"); return err },
		"release":  func() error { _, err := client.Release(t.Context(), 1); return err },
		"find":     func() error { _, err := client.Find(t.Context(), "v0.1.0"); return err },
		"tag":      func() error { _, err := client.TagCommit(t.Context(), "v0.1.0"); return err },
		"draft":    func() error { _, err := client.CreateDraft(t.Context(), release.Reservation{}); return err },
		"publish":  func() error { return client.Publish(t.Context(), 1, "", true) },
		"create":   func() error { return client.CreateTag(t.Context(), "v0.1.0", "a") },
	} {
		if call() == nil {
			t.Errorf("%s: HTTP 403 is no error", name)
		}
	}
	for _, repository := range []string{"", "app", "sphr2k/", "a/b/c"} {
		if _, err := New(nil, repository); err == nil {
			t.Errorf("accepted the repository %q", repository)
		}
	}
}
