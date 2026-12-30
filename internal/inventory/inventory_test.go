package inventory

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"

	"github.com/google/go-github/v94/github"
	"oras.land/oras-go/v2/registry/remote/errcode"

	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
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

// records holds one record. Status answers instead, unless it is 0.
type records struct {
	data   []byte
	status int
	read   []string
}

func (r *records) Resolve(_ context.Context, repository, tag string) (string, error) {
	r.read = append(r.read, repository+":"+tag)
	if r.status != 0 {
		return "", &errcode.ErrorResponse{StatusCode: r.status}
	}
	if r.data == nil {
		return "", nil
	}
	return "sha256:a", nil
}

func (r *records) PullRecord(context.Context, string, string) ([]byte, error) { return r.data, nil }

func TestChannelsOfDataThatAPushReleases(t *testing.T) {
	data, err := os.ReadFile("../record/testdata/mcp-v0.4.0.json")
	if err != nil {
		t.Fatal(err)
	}
	products := []product.Product{{Kind: product.Workers}, {Name: "scheduled", Kind: product.Data}, {Name: "index", Kind: product.Data, OnPush: true}}
	for name, test := range map[string]struct {
		records records
		want    int
		fails   bool
	}{
		"released":        {records{data: data}, 1, false},
		"no channel yet":  {records{}, 0, false},
		"no package yet":  {records{status: http.StatusForbidden}, 0, false},
		"registry is out": {records{status: http.StatusBadGateway}, 0, true},
		"no record":       {records{data: []byte("{}")}, 0, true},
	} {
		got, err := Channels(t.Context(), &test.records, "sphr2k/mcp", products)
		if (err != nil) != test.fails || len(got) != test.want || test.want == 1 && len(got["index-main"]) != 40 {
			t.Errorf("%s: got %v, %v", name, got, err)
		}
		if !slices.Equal(test.records.read, []string{"ghcr.io/sphr2k/mcp-release:index-main"}) {
			t.Errorf("%s: read %q", name, test.records.read)
		}
	}
}
