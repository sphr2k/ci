package registry

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	server "github.com/google/go-containerregistry/pkg/registry"
	godigest "github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/internal/build"
	"github.com/sphr2k/ci/internal/record"
)

const repository = "ghcr.io/sphr2k/mcp-release"

// fake is a registry in memory. Fail can answer a request instead, 0 lets it through.
type fake struct {
	handler  http.Handler
	fail     func(*http.Request) int
	mutex    sync.Mutex // A copy sends its requests in parallel.
	requests []string
}

func (f *fake) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mutex.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	f.mutex.Unlock()
	answer := httptest.NewRecorder()
	if status := f.fail(r); status != 0 {
		answer.WriteHeader(status)
	} else {
		f.handler.ServeHTTP(answer, r)
	}
	result := answer.Result()
	result.Request = r
	return result, nil
}

func start(t *testing.T) (*fake, *Client) {
	t.Helper()
	f := &fake{handler: server.New(server.Logger(log.New(io.Discard, "", 0))), fail: func(*http.Request) int { return 0 }}
	return f, Connect(f, auth.StaticCredential("ghcr.io", auth.EmptyCredential), 0, 0)
}

func load(t *testing.T) (data []byte, digest string) {
	t.Helper()
	data, err := os.ReadFile("../record/testdata/mcp-v0.4.0.json")
	if err != nil {
		t.Fatal(err)
	}
	if digest, err = record.Digest(data); err != nil {
		t.Fatal(err)
	}
	return data, digest
}

func TestARecordIsStoredAndTagged(t *testing.T) {
	_, client := start(t)
	data, digest := load(t)
	if got, err := client.Resolve(t.Context(), repository, "v0.4.0"); got != "" || err != nil {
		t.Errorf("a missing tag: got %q, %v", got, err)
	}
	for range 2 { // A second run finds the parts of the first one.
		if err := client.PushRecord(t.Context(), repository, "record-1", data); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.Tag(t.Context(), repository, digest, "v0.4.0"); err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{"record-1", "v0.4.0"} {
		if got, err := client.Resolve(t.Context(), repository, tag); got != digest || err != nil {
			t.Errorf("%s: got %q, %v", tag, got, err)
		}
	}
	if got, err := client.PullRecord(t.Context(), repository, digest); err != nil || !bytes.Equal(got, data) {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestAFailedReadIsNoMissingTag(t *testing.T) {
	f, client := start(t)
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusBadRequest} {
		f.fail = func(*http.Request) int { return status }
		if got, err := client.Resolve(t.Context(), repository, "v0.4.0"); got != "" || err == nil {
			t.Errorf("HTTP %d: got %q, %v", status, got, err)
		}
	}
}

// GHCR did not show a tag that it had just stored, which stopped the release of flareding v0.2.14.
func TestGHCRShowsATagLate(t *testing.T) {
	data, digest := load(t)
	older := append(bytes.Clone(data), '\n')
	for name, before := range map[string][]byte{"new tag": nil, "moved tag": older} {
		for late, works := range map[int]bool{0: true, 2: true, 3: false} {
			f, client := start(t)
			var stale string
			if before != nil {
				if err := client.PushRecord(t.Context(), repository, "main", before); err != nil {
					t.Fatal(err)
				}
				stale, _ = client.Resolve(t.Context(), repository, "main")
			}
			if err := client.PushRecord(t.Context(), repository, "main", data); err != nil {
				t.Fatal(err)
			}
			current := f.handler
			f.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/manifests/main") && late > 0 {
					late--
					if stale == "" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					r.URL.Path = strings.TrimSuffix(r.URL.Path, "main") + stale
				}
				current.ServeHTTP(w, r)
			})
			if err := client.Await(t.Context(), repository, digest, "main"); (err == nil) != works {
				t.Errorf("%s, works %t: got %v", name, works, err)
			}
		}
	}
	// A failed read is no late tag.
	f, client := start(t)
	f.fail = func(*http.Request) int { return http.StatusForbidden }
	if err := client.Await(t.Context(), repository, digest, "main"); err == nil || len(f.requests) != 1 {
		t.Errorf("got %v after %q", err, f.requests)
	}
}

func TestGHCRForgetsAStoredPart(t *testing.T) {
	data, digest := load(t)
	manifest := func(r *http.Request) bool {
		return r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/")
	}
	for failures, works := range map[int]bool{1: true, 2: true, 3: false} {
		f, client := start(t)
		count := 0
		f.fail = func(r *http.Request) int {
			if manifest(r) && count < failures {
				count++
				return http.StatusNotFound
			}
			return 0
		}
		err := client.PushRecord(t.Context(), repository, "v0.4.0", data)
		if got, _ := client.Resolve(t.Context(), repository, "v0.4.0"); (err == nil) != works || (got == digest) != works {
			t.Errorf("%d failures: got %q, %v", failures, got, err)
		}
	}
	// Any other answer is final.
	f, client := start(t)
	f.fail = func(r *http.Request) int {
		if manifest(r) {
			return http.StatusForbidden
		}
		return 0
	}
	if err := client.PushRecord(t.Context(), repository, "v0.4.0", data); err == nil {
		t.Error("accepted HTTP 403")
	}
	puts := 0
	for _, request := range f.requests {
		if strings.HasPrefix(request, "PUT") && strings.Contains(request, "/manifests/") {
			puts++
		}
	}
	if puts != 1 {
		t.Errorf("tried %d times", puts)
	}
}

func TestUnusableReferences(t *testing.T) {
	f, client := start(t)
	data, digest := load(t)
	for name, call := range map[string]func() error{
		"tag as digest":          func() error { return client.Tag(t.Context(), repository, "v0.4.0", "main") },
		"unknown digest":         func() error { return client.Tag(t.Context(), repository, digest, "main") },
		"unknown record":         func() error { _, err := client.PullRecord(t.Context(), repository, digest); return err },
		"repository with a tag":  func() error { _, err := client.Resolve(t.Context(), repository+":main", "main"); return err },
		"record without content": func() error { return client.PushRecord(t.Context(), repository, "main", nil) },
		"repository of nothing":  func() error { return client.PushRecord(t.Context(), "sphr2k", "main", data) },
	} {
		if call() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, request := range f.requests {
		if !strings.HasPrefix(request, "GET") && !strings.HasPrefix(request, "HEAD") {
			t.Errorf("wrote %s", request)
		}
	}
}

func TestAttach(t *testing.T) {
	f, client := start(t)
	data, digest := load(t)
	if err := client.Attach(t.Context(), repository, digest, "https://example.com", []byte("{}")); err == nil {
		t.Error("attached to nothing")
	}
	if err := client.PushRecord(t.Context(), repository, "record-1", data); err != nil {
		t.Fatal(err)
	}
	// GHCR refuses to delete the earlier list of attachments.
	f.fail = func(r *http.Request) int {
		if r.Method == http.MethodDelete {
			return http.StatusMethodNotAllowed
		}
		return 0
	}
	for _, bundle := range []string{`{"a":1}`, `{"b":2}`} {
		if err := client.Attach(t.Context(), repository, digest, "https://example.com", []byte(bundle)); err != nil {
			t.Fatal(err)
		}
	}
	image, err := evidence.Client{Transport: f}.Open(repository + "@" + digest)
	if err != nil {
		t.Fatal(err)
	}
	if found, err := image.Referrers(t.Context(), evidence.BundleType); err != nil || len(found) != 2 {
		t.Errorf("got %v, %v", found, err)
	}
	if got, err := client.Resolve(t.Context(), repository, "record-1"); err != nil || got != digest {
		t.Errorf("the artifact has changed: %q, %v", got, err)
	}
}

func TestDescribe(t *testing.T) {
	f, client := start(t)
	put := func(kind, body string) string {
		digest := godigest.FromString(body).String()
		request := httptest.NewRequest(http.MethodPut, "https://ghcr.io/v2/sphr2k/app/manifests/"+digest, strings.NewReader(body))
		request.Header.Set("Content-Type", kind)
		if answer, _ := f.RoundTrip(request); answer.StatusCode != http.StatusCreated {
			t.Fatal(answer.Status)
		}
		return digest
	}
	child := put(ocispec.MediaTypeImageManifest, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`)
	index := func(platforms ...string) string {
		var entries []string
		for _, platform := range platforms {
			entries = append(entries, `{"digest":"`+child+`"`+platform+`}`)
		}
		return put(ocispec.MediaTypeImageIndex, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[`+strings.Join(entries, ",")+`]}`)
	}
	const amd64, arm64 = `,"platform":{"os":"linux","architecture":"amd64"}`, `,"platform":{"os":"linux","architecture":"arm64"}`
	kind, platforms, err := client.Describe(t.Context(), "ghcr.io/sphr2k/app", index(amd64, arm64))
	if err != nil || kind != ocispec.MediaTypeImageIndex || !maps.Equal(platforms, map[string]string{"linux/amd64": child, "linux/arm64": child}) {
		t.Errorf("index: got %q, %v, %v", kind, platforms, err)
	}
	if kind, platforms, err = client.Describe(t.Context(), "ghcr.io/sphr2k/app", child); err != nil || kind != ocispec.MediaTypeImageManifest || platforms != nil {
		t.Errorf("manifest: got %q, %v, %v", kind, platforms, err)
	}
	image := func(config string) string {
		digest := godigest.FromString(config)
		request := httptest.NewRequest(http.MethodPost, "https://ghcr.io/v2/sphr2k/app/blobs/uploads/?digest="+digest.String(), strings.NewReader(config))
		if answer, _ := f.RoundTrip(request); answer.StatusCode != http.StatusCreated {
			t.Fatal(answer.Status)
		}
		return put(ocispec.MediaTypeImageManifest, fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d}}`, digest, len(config)))
	}
	single := image(`{"os":"linux","architecture":"arm64","config":{}}`)
	if kind, platforms, err = client.Describe(t.Context(), "ghcr.io/sphr2k/app", single); err != nil || kind != ocispec.MediaTypeImageManifest || !maps.Equal(platforms, map[string]string{"linux/arm64": single}) {
		t.Errorf("image without an index: got %q, %v, %v", kind, platforms, err)
	}
	for name, digest := range map[string]string{"image without a platform": image(`{"os":"linux"}`), "platform twice": index(amd64, amd64), "no platform": index(amd64, ""), "missing": godigest.FromString("other").String()} {
		if _, _, err := client.Describe(t.Context(), "ghcr.io/sphr2k/app", digest); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPushIndex(t *testing.T) {
	f, client := start(t)
	body := `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json"}`
	image := godigest.FromString(body).String()
	request := httptest.NewRequest(http.MethodPut, "https://ghcr.io/v2/sphr2k/app/manifests/"+image, strings.NewReader(body))
	request.Header.Set("Content-Type", ocispec.MediaTypeImageManifest)
	if answer, _ := f.RoundTrip(request); answer.StatusCode != http.StatusCreated {
		t.Fatal(answer.Status)
	}
	index, err := client.PushIndex(t.Context(), "ghcr.io/sphr2k/app", image, "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	kind, platforms, err := client.Describe(t.Context(), "ghcr.io/sphr2k/app", index)
	if err != nil || kind != ocispec.MediaTypeImageIndex || !maps.Equal(platforms, map[string]string{"linux/amd64": image}) {
		t.Errorf("got %q, %v, %v", kind, platforms, err)
	}
	if again, err := client.PushIndex(t.Context(), "ghcr.io/sphr2k/app", image, "linux/amd64"); err != nil || again != index {
		t.Errorf("the same image has another index: %s, %v", again, err)
	}
	for name, digest := range map[string]string{"an index": index, "missing": godigest.FromString("other").String()} {
		if _, err := client.PushIndex(t.Context(), "ghcr.io/sphr2k/app", digest, "linux/amd64"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The evidence of a file is found through the manifest of its bytes. Another manifest would hide the published evidence.
func TestFileManifestIsThePublishedOne(t *testing.T) {
	published := tape(t)
	const tag = "file-05a970a376a61ce8255157a676d34d2cb75389172b3334919e737d53379cc174"
	want := published.Content[published.Tags[tag]]
	var manifest ocispec.Manifest
	if err := json.Unmarshal(want, &manifest); err != nil {
		t.Fatal(err)
	}
	got, err := fileManifest(ocispec.Descriptor{MediaType: manifest.Layers[0].MediaType, Digest: manifest.Layers[0].Digest, Size: manifest.Layers[0].Size})
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s\n%v", got, want, err)
	}
}

func TestFile(t *testing.T) {
	f, client := start(t)
	const evidenceRepository = "ghcr.io/sphr2k/app-evidence"
	directory := t.TempDir()
	path := directory + "/app.tar.gz"
	if err := os.WriteFile(path, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := client.PushFile(t.Context(), evidenceRepository, path)
	if err != nil {
		t.Fatal(err)
	}
	count := len(f.requests)
	if again, err := client.PushFile(t.Context(), evidenceRepository, path); err != nil || again != digest {
		t.Errorf("got %s, %v", again, err)
	}
	for _, request := range f.requests[count:] {
		if !strings.HasPrefix(request, "HEAD") && !strings.HasPrefix(request, "GET") {
			t.Errorf("wrote again: %s", request)
		}
	}
	content := godigest.FromString("content")
	if image, err := (evidence.Client{Transport: f}).OpenFile(t.Context(), evidenceRepository, content, 7); err != nil || image.Digest().String() != digest {
		t.Errorf("not found: %v", err)
	}
	blob := ocispec.Descriptor{MediaType: "application/octet-stream", Digest: content, Size: 7}
	if err := client.Download(t.Context(), evidenceRepository, blob, directory+"/copy"); err != nil {
		t.Error(err)
	}
	if got, err := os.ReadFile(directory + "/copy"); err != nil || string(got) != "content" {
		t.Errorf("got %q, %v", got, err)
	}
	blob.Size = 6
	if err := client.Download(t.Context(), evidenceRepository, blob, directory+"/other"); err == nil {
		t.Error("accepted another size")
	}
	// A tag that somebody has moved is not overwritten.
	data, record := load(t)
	if err := client.PushRecord(t.Context(), evidenceRepository, "file-"+content.Encoded(), data); err != nil {
		t.Fatal(err)
	}
	if _, err := client.PushFile(t.Context(), evidenceRepository, path); err == nil {
		t.Errorf("replaced %s", record)
	}
}

func TestGHCRShowsAManifestLate(t *testing.T) {
	data, digest := load(t)
	for late, works := range map[int]bool{2: true, 3: false} {
		f, client := start(t)
		if err := client.PushRecord(t.Context(), repository, "record-1", data); err != nil {
			t.Fatal(err)
		}
		f.fail = func(r *http.Request) int {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, digest) && late > 0 {
				late--
				return http.StatusNotFound
			}
			return 0
		}
		if err := client.Tag(t.Context(), repository, digest, "v0.4.0"); (err == nil) != works {
			t.Errorf("works is %t: %v", works, err)
		}
	}
}

type recorded struct {
	Content map[string][]byte
	Tags    map[string]string
}

// tape is what ghcr.io returned for published releases.
func tape(t *testing.T) (result recorded) {
	t.Helper()
	file, err := os.Open("../proof/testdata/registry.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	text, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewDecoder(text).Decode(&result); err != nil {
		t.Fatal(err)
	}
	return result
}

// OpenTofu and mise read what the scripts have published. The same files have to give the same documents.
func TestPushFilesKeepsThePublishedFormat(t *testing.T) {
	published := tape(t)
	var want ocispec.Index
	var wanted []byte
	for _, content := range published.Content {
		var index ocispec.Index
		if json.Unmarshal(content, &index) == nil && index.ArtifactType == "application/vnd.opentofu.provider" {
			want, wanted = index, content
		}
	}
	if wanted == nil {
		t.Fatal("no published provider")
	}
	f, client := start(t)
	files := map[string]string{}
	directory := t.TempDir()
	for _, entry := range want.Manifests {
		platform := entry.Platform.OS + "/" + entry.Platform.Architecture
		files[platform] = directory + "/" + strings.ReplaceAll(platform, "/", "_") + ".zip"
		if err := os.WriteFile(files[platform], []byte(platform), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	index := build.Index{Version: want.Annotations[ocispec.AnnotationVersion], Commit: want.Annotations[ocispec.AnnotationRevision], Type: want.ArtifactType,
		FileType: "application/vnd.opentofu.provider-target", MediaType: "archive/zip", Files: files}
	digest, err := client.PushFiles(t.Context(), repository, index)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := client.PushFiles(t.Context(), repository, index); err != nil || again != digest {
		t.Errorf("the same files gave %s and %s, %v", digest, again, err)
	}
	fetch := func(digest string) []byte {
		request := httptest.NewRequest(http.MethodGet, "https://ghcr.io/v2/sphr2k/mcp-release/manifests/"+digest, nil)
		answer, _ := f.RoundTrip(request)
		text, err := io.ReadAll(answer.Body)
		if err != nil || answer.StatusCode != http.StatusOK {
			t.Fatal(answer.Status, err)
		}
		return text
	}
	raw := fetch(digest)
	var got ocispec.Index
	if err := json.Unmarshal(raw, &got); err != nil || len(got.Manifests) != len(want.Manifests) {
		t.Fatalf("got %s, %v", raw, err)
	}
	// Only what follows from the files themselves differs.
	for n := range got.Manifests {
		child, wantedChild := fetch(got.Manifests[n].Digest.String()), published.Content[want.Manifests[n].Digest.String()]
		var ours, theirs ocispec.Manifest
		if err := errors.Join(json.Unmarshal(child, &ours), json.Unmarshal(wantedChild, &theirs)); err != nil {
			t.Fatal(err)
		}
		if ours.Config.Digest != theirs.Config.Digest || ours.Layers[0].Annotations[ocispec.AnnotationTitle] == "" {
			t.Errorf("got %s, want %s", child, wantedChild)
		}
		ours.Layers[0].Digest, ours.Layers[0].Size, ours.Layers[0].Annotations = theirs.Layers[0].Digest, theirs.Layers[0].Size, theirs.Layers[0].Annotations
		ours.Annotations = theirs.Annotations
		if one, _ := json.Marshal(ours); !bytes.Equal(one, wantedChild) {
			t.Errorf("got\n%s\nwant\n%s", one, wantedChild)
		}
		got.Manifests[n].Digest, got.Manifests[n].Size = want.Manifests[n].Digest, want.Manifests[n].Size
	}
	if one, _ := json.Marshal(got); !bytes.Equal(one, wanted) {
		t.Errorf("got\n%s\nwant\n%s", one, wanted)
	}
}

func TestPushPackageKeepsThePublishedFormat(t *testing.T) {
	var want map[string]any
	for _, content := range tape(t).Content {
		var manifest map[string]any
		if json.Unmarshal(content, &manifest) == nil && manifest["artifactType"] == "application/vnd.sphr2k.data.v1" {
			want = manifest
		}
	}
	if want == nil {
		t.Fatal("no published package")
	}
	f, client := start(t)
	path := t.TempDir() + "/stations-index.tar.gz"
	if err := os.WriteFile(path, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := client.PushPackage(t.Context(), repository, "application/vnd.sphr2k.data.v1", path)
	if err != nil {
		t.Fatal(err)
	}
	answer, _ := f.RoundTrip(httptest.NewRequest(http.MethodGet, "https://ghcr.io/v2/sphr2k/mcp-release/manifests/"+digest, nil))
	var got map[string]any
	if err := json.NewDecoder(answer.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	for _, manifest := range []map[string]any{got, want} {
		layer := manifest["layers"].([]any)[0].(map[string]any)
		delete(layer, "digest")
		delete(layer, "size")
		delete(manifest["config"].(map[string]any), "data") // The same two bytes, written into the manifest.
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if _, err := client.PushPackage(t.Context(), repository, "application/x", path); err == nil {
		t.Error("accepted an unknown type")
	}
}

func TestPullPackage(t *testing.T) {
	f, client := start(t)
	path := t.TempDir() + "/data.tar.gz"
	if err := os.WriteFile(path, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := client.PushPackage(t.Context(), repository, "application/vnd.sphr2k.data.v1", path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := client.PullPackage(t.Context(), repository, digest, "application/vnd.sphr2k.data.v1"); err != nil || string(got) != "content" {
		t.Errorf("got %q, %v", got, err)
	}
	if _, err := client.PullPackage(t.Context(), repository, digest, "application/vnd.sphr2k.other.v1"); err == nil {
		t.Error("accepted another type")
	}
	handler := f.handler
	f.handler = http.HandlerFunc(func(answer http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/blobs/") {
			_, _ = fmt.Fprint(answer, "c0ntent")
			return
		}
		handler.ServeHTTP(answer, r)
	})
	if _, err := client.PullPackage(t.Context(), repository, digest, "application/vnd.sphr2k.data.v1"); err == nil {
		t.Error("accepted other content")
	}
}

func TestCopyImage(t *testing.T) {
	_, from := start(t)
	data, digest := load(t)
	if err := from.PushRecord(t.Context(), repository, "v1", data); err != nil {
		t.Fatal(err)
	}
	f, to := start(t)
	for range 2 { // A second copy finds everything.
		if err := from.CopyImage(t.Context(), repository, digest, to, "ghcr.io/other/app", "copy"); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := to.PullRecord(t.Context(), "ghcr.io/other/app", digest); err != nil || !bytes.Equal(got, data) {
		t.Errorf("got %q, %v", got, err)
	}
	if got, err := to.Resolve(t.Context(), "ghcr.io/other/app", "copy"); got != digest || err != nil {
		t.Errorf("got %q, %v", got, err)
	}
	f.fail = func(r *http.Request) int {
		if r.Method == http.MethodPut {
			return http.StatusForbidden
		}
		return 0
	}
	if err := from.CopyImage(t.Context(), repository, digest, to, "ghcr.io/other/new", "copy"); err == nil {
		t.Error("accepted a refused copy")
	}
}

// oras pull in actions/cictl names both files by their titles.
func TestPushSigned(t *testing.T) {
	f, client := start(t)
	if err := client.PushSigned(t.Context(), repository, "commit-linux-amd64", "application/vnd.sphr2k.cictl.v1", "cictl-linux-amd64", []byte("binary"), []byte("bundle")); err != nil {
		t.Fatal(err)
	}
	get := func(path string) []byte {
		answer, _ := f.RoundTrip(httptest.NewRequest(http.MethodGet, "https://ghcr.io/v2/sphr2k/mcp-release/"+path, nil))
		body, _ := io.ReadAll(answer.Body)
		return body
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(get("manifests/commit-linux-amd64"), &manifest); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, layer := range manifest.Layers {
		got[layer.Annotations[ocispec.AnnotationTitle]] = string(get("blobs/" + layer.Digest.String()))
	}
	if want := map[string]string{"cictl-linux-amd64": "binary", "cictl-linux-amd64.json": "bundle"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if manifest.ArtifactType != "application/vnd.sphr2k.cictl.v1" {
		t.Errorf("got the type %q", manifest.ArtifactType)
	}
}
