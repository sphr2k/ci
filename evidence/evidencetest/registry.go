// Package evidencetest serves the published evidence of one Kairos edge image
// and of one file without a network. Its files are public and unchanged copies
// from ghcr.io.
package evidencetest

import (
	"bytes"
	"embed"
	"encoding/json"
	"io"
	"net/http"
	"path"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/sigstore/sigstore-go/pkg/root"
)

// Ref is approved with sequence 2.
const (
	Ref = "ghcr.io/sphr2k/platform/kairos-edge@" + id
	id  = "sha256:93702e390236e915c3072f6c4deea10fbda0ccb3d224ef469c23b5cd5020039f"
)

// FileRepository holds the evidence of the file file.txt, the signed receipt of a
// module check.
const (
	FileRepository = "ghcr.io/sphr2k/platform-evidence"
	fileTag        = "file-2bf448d8ce03894781a0cd99ad87d533390a33dbcbc0bd7571fa1befe643df65"
)

//go:embed testdata
var files embed.FS

func File(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := files.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Trust is the GitHub trust root that was current when the image was approved.
func Trust(t *testing.T) root.TrustedMaterial {
	t.Helper()
	r, err := root.NewTrustedRootFromJSON(File(t, "trusted-root.json"))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Registry answers like GHCR: no referrers API, but a referrers tag.
type Registry struct {
	Content   map[string][]byte // manifests and blobs by digest
	Referrers []byte
	Tags      map[string]string // digest behind a tag
	Status    int               // answers every request with this code if set
	Login     string            // Basic credentials that every request needs if set
}

func New(t *testing.T) *Registry {
	r := &Registry{Content: map[string][]byte{}, Referrers: File(t, "referrers.json")}
	for _, name := range []string{"index.json", "build-manifest.json", "build-bundle.json", "approval-manifest.json", "approval-bundle.json",
		"file-bundle-manifest.json", "file-bundle.json"} {
		r.Put(File(t, name))
	}
	manifest := r.Put(File(t, "file-manifest.json"))
	r.Tags = map[string]string{fileTag: manifest, strings.Replace(manifest, ":", "-", 1): r.Put(File(t, "file-referrers.json"))}
	return r
}

func (r *Registry) Put(content []byte) string {
	d := digest.FromBytes(content).String()
	r.Content[d] = content
	return d
}

func (r *Registry) RoundTrip(request *http.Request) (*http.Response, error) {
	name := path.Base(request.URL.Path)
	if user, password, _ := request.BasicAuth(); r.Login != "" && user+":"+password != r.Login {
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{"Www-Authenticate": {`Basic realm="test"`}}, Body: http.NoBody, Request: request}, nil
	}
	// The client of cosign asks this before anything else.
	if request.URL.Path == "/v2/" && r.Status == 0 {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: request}, nil
	}
	tagged := r.Tags[name]
	if tagged != "" {
		name = tagged
	}
	body, status := r.Content[name], http.StatusOK
	if name == strings.Replace(id, ":", "-", 1) {
		body = r.Referrers
	}
	if strings.Contains(request.URL.Path, "/referrers/") {
		body = nil
	}
	if body == nil {
		body, status = []byte(`{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`), http.StatusNotFound
	}
	if r.Status != 0 {
		status = r.Status
	}
	var typed struct{ MediaType string }
	header := http.Header{"Content-Type": {"application/octet-stream"}}
	if json.Unmarshal(body, &typed) == nil && typed.MediaType != "" {
		header.Set("Content-Type", typed.MediaType)
	}
	if tagged != "" {
		header.Set("Docker-Content-Digest", tagged)
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: request}, nil
}
