package inventory

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/google/go-github/v94/github"

	"github.com/sphr2k/ci/internal/plan"
)

func TestCollectReadsEveryPageOnce(t *testing.T) {
	requests := map[string]int{}
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests[r.URL.Path+"?page="+r.URL.Query().Get("page")]++
		switch {
		case r.URL.Path == "/repos/sphr2k/app/branches/main":
			_, _ = fmt.Fprint(w, `{"commit":{"sha":"a"},"protected":true}`)
		case r.URL.Path == "/repos/sphr2k/app/tags":
			_, _ = fmt.Fprint(w, `[{"name":"v0.1.0","commit":{"sha":"b"}}]`)
		case r.URL.Query().Get("page") == "2":
			_, _ = fmt.Fprint(w, `[{"id":1,"tag_name":"v0.1.0","immutable":true,"target_commitish":"b"}]`)
		default:
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/sphr2k/app/releases?page=2>; rel="next"`, server.URL))
			_, _ = fmt.Fprint(w, `[{"id":2,"tag_name":"v0.2.0","draft":true,"prerelease":true,"target_commitish":"a"}]`)
		}
	}))
	defer server.Close()
	client, err := github.NewClient(github.WithURLs(&server.URL, nil))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Collect(context.Background(), client, "sphr2k/app")
	if err != nil {
		t.Fatal(err)
	}
	want := []plan.Release{{ID: 2, Tag: "v0.2.0", Draft: true, Prerelease: true, Source: "a"}, {ID: 1, Tag: "v0.1.0", Immutable: true, Source: "b"}}
	if got.Main != (plan.Branch{SHA: "a", Protected: true}) || !slices.Equal(got.Releases, want) ||
		!maps.Equal(got.Tags, map[string]string{"v0.1.0": "b"}) {
		t.Errorf("got %+v", got)
	}
	for request, count := range requests {
		if count != 1 {
			t.Errorf("%s was read %d times", request, count)
		}
	}
}
