package deploy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	server "github.com/google/go-containerregistry/pkg/registry"
	godigest "github.com/opencontainers/go-digest"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/sphr2k/ci/internal/registry"
)

const (
	account   = "0123456789abcdef0123456789abcdef"
	namespace = "fedcba9876543210fedcba9876543210"
	oldImage  = cloudflareRegistry + "/" + account + "/app@sha256:old"
)

// world is everything a deployment reaches: the registries, Cloudflare, the storage and the deployed service.
type world struct {
	t        *testing.T
	ghcr     http.Handler
	images   http.Handler
	env      map[string]string
	log      bytes.Buffer
	requests []string // Writes only, without the registries.

	// Cloudflare.
	fail        map[string]int // Requests that it refuses, with the status.
	versions    []map[string]any
	shares      [][]share // Newest first.
	application map[string]any
	target      string // The image of the running rollout.
	polls       int
	stuck       bool
	namespaces  []map[string]any
	named       bool // The answer to a new version names the namespace.
	wanted      []string
	uploads     map[string]string
	syncs       int

	// The service and the storage.
	service http.HandlerFunc
	objects map[string][]byte
	kinds   map[string]string
}

func start(t *testing.T) *world {
	quiet := server.Logger(log.New(io.Discard, "", 0))
	return &world{t: t, ghcr: server.New(quiet), images: server.New(quiet), fail: map[string]int{}, uploads: map[string]string{},
		objects: map[string][]byte{}, kinds: map[string]string{},
		env: map[string]string{"CLOUDFLARE_API_TOKEN": "api-token", "DATA_ACCESS_KEY_ID": "id", "DATA_SECRET_ACCESS_KEY": "s3-secret", "ACCESS_SECRET": "access-secret"}}
}

func (w *world) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	answer := httptest.NewRecorder()
	switch r.URL.Host {
	case "ghcr.io":
		w.ghcr.ServeHTTP(answer, r)
	case cloudflareRegistry:
		if user, password, _ := r.BasicAuth(); user != "robot" || password != "push" {
			answer.Header().Set("WWW-Authenticate", `Basic realm="cloudflare"`)
			answer.WriteHeader(http.StatusUnauthorized)
		} else {
			w.images.ServeHTTP(answer, r)
		}
	case "api.cloudflare.com":
		w.cloudflare(answer, r)
	case "storage.example":
		w.storage(answer, r)
	default:
		w.service(answer, r)
	}
	result := answer.Result()
	result.Request = r
	return result, nil
}

func (w *world) cloudflare(answer http.ResponseWriter, r *http.Request) {
	path, found := strings.CutPrefix(r.URL.Path, "/client/v4/accounts/"+account)
	if !found || r.Header.Get("User-Agent") != userAgent {
		w.t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}
	if token := map[bool]string{true: "upload-token", false: "api-token"}[path == "/workers/assets/upload"]; r.Header.Get("Authorization") != "Bearer "+token {
		w.t.Errorf("%s: wrong token", path)
	}
	key := r.Method + " " + path
	if r.Method != http.MethodGet {
		w.requests = append(w.requests, key)
	}
	if status := w.fail[key]; status != 0 {
		answer.WriteHeader(status)
		_, _ = fmt.Fprint(answer, `{"success":false,"errors":[{"code":10021,"message":"the text quotes a-secret-value"}]}`)
		return
	}
	var body map[string]any
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	var result any
	switch key {
	case "POST /workers/scripts/app/assets-upload-session":
		buckets := [][]string{}
		if len(w.wanted) > 0 {
			buckets = append(buckets, w.wanted)
		}
		result = map[string]any{"jwt": "upload-token", "buckets": buckets}
	case "POST /workers/assets/upload":
		r.Body = io.NopCloser(bytes.NewReader(raw))
		reader, err := r.MultipartReader()
		if err != nil {
			w.t.Fatal(err)
		}
		for {
			part, err := reader.NextPart()
			if err != nil {
				break
			}
			text, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, part))
			w.uploads[part.FormName()] = part.Header.Get("Content-Type") + " " + string(text)
		}
		result = map[string]any{"jwt": "done-token"}
	case "GET /workers/scripts/app/deployments":
		list := []any{}
		for _, shares := range w.shares {
			list = append(list, map[string]any{"id": "x", "versions": shares})
		}
		result = map[string]any{"deployments": list}
	case "POST /workers/scripts/app/deployments":
		var request struct{ Versions []share }
		_ = json.Unmarshal(raw, &request)
		w.shares = slices.Insert(w.shares, 0, request.Versions)
		result = map[string]any{}
	case "POST /workers/workers/worker-id/versions":
		w.versions = append(w.versions, body)
		answered := map[string]any{"id": fmt.Sprintf("v%d", len(w.versions))}
		if w.named {
			answered["bindings"] = []any{map[string]any{"name": "BOX", "type": "durable_object_namespace", "class_name": "Box", "namespace_id": namespace}}
		}
		result = answered
	case "POST /containers/registries/" + cloudflareRegistry + "/credentials":
		result = map[string]any{"account_id": account, "registry_host": cloudflareRegistry, "username": "robot", "password": "push"}
	case "GET /workers/durable_objects/namespaces":
		result = w.namespaces
	case "GET /containers/applications":
		list := []any{}
		if w.application != nil {
			list = append(list, w.application)
		}
		result = list
	case "POST /containers/applications":
		w.application = map[string]any{"id": "app-id"}
		maps.Copy(w.application, body)
		result = w.application
	case "POST /containers/applications/app-id/rollouts":
		w.target = body["target_configuration"].(map[string]any)["image"].(string)
		w.application["active_rollout_id"], w.polls = "rollout", 0
		result = map[string]any{}
	case "GET /containers/applications/app-id":
		if w.polls++; w.polls > 1 && !w.stuck && w.target != "" {
			w.application["configuration"], w.application["active_rollout_id"], w.target = map[string]any{"image": w.target}, "", ""
		}
		result = w.application
	case "POST /access/ai-controls/mcp/servers/yt_dlp/sync":
		if w.syncs++; w.syncs < 3 {
			answer.WriteHeader(http.StatusBadGateway)
			return
		}
	default:
		w.t.Errorf("unexpected request %s", key)
	}
	_ = json.NewEncoder(answer).Encode(map[string]any{"success": true, "errors": []any{}, "result": result})
}

func (w *world) storage(answer http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=id/") {
		w.t.Error("the request is not signed")
	}
	key := strings.TrimPrefix(r.URL.Path, "/bucket/")
	if status := w.fail[r.Method+" "+key]; status != 0 {
		answer.WriteHeader(status)
		return
	}
	if r.Method == http.MethodPut {
		w.requests = append(w.requests, key)
		w.objects[key], _ = io.ReadAll(r.Body)
		w.kinds[key] = r.Header.Get("Content-Type")
		return
	}
	content, found := w.objects[key]
	if !found {
		answer.WriteHeader(http.StatusNotFound)
	}
	_, _ = answer.Write(content)
}

func (w *world) environment() Environment {
	return Environment{Registry: registry.Connect(w, auth.StaticCredential("ghcr.io", auth.EmptyCredential)), Transport: w,
		Getenv: func(name string) string { return w.env[name] }, Log: &w.log}
}

func (w *world) run(config Config) error { return Run(w.t.Context(), w.environment(), config) }

// archive is a package. An entry with a type is not a file.
func archive(t *testing.T, files map[string]string, extra ...tar.Header) []byte {
	t.Helper()
	var result bytes.Buffer
	compressed := gzip.NewWriter(&result)
	writer := tar.NewWriter(compressed)
	add := func(header tar.Header, content string) {
		header.Size, header.Mode = int64(len(content)), 0o600
		if err := writer.WriteHeader(&header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, content); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		add(tar.Header{Name: name, Typeflag: tar.TypeReg}, files[name])
	}
	for _, header := range extra {
		add(header, "")
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	return result.Bytes()
}

// release stores a package and returns its reference.
func (w *world) release(repository, kind string, files map[string]string) string {
	w.t.Helper()
	path := filepath.Join(w.t.TempDir(), "package.tar.gz")
	if err := os.WriteFile(path, archive(w.t, files), 0o600); err != nil {
		w.t.Fatal(err)
	}
	digest, err := w.environment().Registry.PushPackage(w.t.Context(), repository, kind, path)
	if err != nil {
		w.t.Fatal(err)
	}
	return repository + "@" + digest
}

// image stores an image with an index and returns the reference of the index and the digest of the image.
func (w *world) image(repository, platform string) (reference, digest string) {
	w.t.Helper()
	name := strings.TrimPrefix(repository, "ghcr.io/")
	send := func(method, path, kind, body string) string {
		request := httptest.NewRequest(method, "https://ghcr.io/v2/"+name+path+godigest.FromString(body).String(), strings.NewReader(body))
		request.Header.Set("Content-Type", kind)
		if answer, _ := w.RoundTrip(request); answer.StatusCode != http.StatusCreated {
			w.t.Fatal(answer.Status)
		}
		return godigest.FromString(body).String()
	}
	goos, goarch, _ := strings.Cut(platform, "/")
	config := fmt.Sprintf(`{"os":%q,"architecture":%q}`, goos, goarch)
	const kind = "application/vnd.oci.image.manifest.v1+json"
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},"layers":[]}`,
		kind, send(http.MethodPost, "/blobs/uploads/?digest=", "", config), len(config))
	digest = send(http.MethodPut, "/manifests/", kind, manifest)
	root, err := w.environment().Registry.PushIndex(w.t.Context(), repository, digest, platform)
	if err != nil {
		w.t.Fatal(err)
	}
	return repository + "@" + root, digest
}

func TestParse(t *testing.T) {
	config, err := Parse(`{"reference": "r", "worker": {"account": "a", "container": null, "health": {"url": "u", "mcp": {"tools": ["x"]}}}}`)
	if err != nil || config.Worker == nil || config.Worker.Container != nil || config.Worker.Health.MCP.Tools[0] != "x" {
		t.Errorf("got %+v, %v", config, err)
	}
	for _, text := range []string{"", "[]", `{"worker": {"helth": {"url": "a-secret-value"}}}`, `{"a-secret-value": 1}`} {
		if _, err := Parse(text); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: got %v", text, err)
		}
	}
}

func TestRunRefuses(t *testing.T) {
	w := start(t)
	data := w.release("ghcr.io/o/app/data", dataPackage, map[string]string{"a": "b"})
	portal := &PortalServer{Account: account, ID: "yt_dlp"}
	for name, config := range map[string]Config{
		"no target":          {Reference: data},
		"two targets":        {Reference: data, Worker: &Worker{}, Bucket: &Bucket{}},
		"needless component": {Reference: data, PortalServer: portal},
		"tag":                {Reference: "ghcr.io/o/app/data:v1", Bucket: &Bucket{}},
		"other type":         {Reference: data, Worker: &Worker{}},
		"unknown component":  {Reference: "ghcr.io/o/app/data@" + godigest.FromString("other").String(), Bucket: &Bucket{}},
		"invalid account":    {PortalServer: &PortalServer{Account: "../x", ID: "yt_dlp"}},
		"invalid server":     {PortalServer: &PortalServer{Account: account, ID: "../x"}},
	} {
		if err := w.run(config); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(w.requests) != 0 {
		t.Errorf("wrote %v", w.requests)
	}
}

func TestUnpack(t *testing.T) {
	files, err := unpack(archive(t, map[string]string{"a/b.txt": "text"}, tar.Header{Name: "c/", Typeflag: tar.TypeDir}))
	if err != nil || len(files) != 1 || string(files["a/b.txt"]) != "text" {
		t.Errorf("got %v, %v", files, err)
	}
	for name, header := range map[string]tar.Header{
		"outside":  {Name: "../b", Typeflag: tar.TypeReg},
		"absolute": {Name: "/b", Typeflag: tar.TypeReg},
		"unclean":  {Name: "a/../b", Typeflag: tar.TypeReg},
		"link":     {Name: "b", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink},
		"twice":    {Name: "a", Typeflag: tar.TypeReg},
	} {
		if _, err := unpack(archive(t, map[string]string{"a": "x"}, header)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := unpack([]byte("no archive")); err == nil {
		t.Error("accepted other content")
	}
}

func TestPortalServer(t *testing.T) {
	w := start(t)
	if err := w.run(Config{PortalServer: &PortalServer{Account: account, ID: "yt_dlp"}}); err != nil || w.syncs != 3 {
		t.Errorf("got %d attempts, %v", w.syncs, err)
	}
	w = start(t)
	w.fail["POST /access/ai-controls/mcp/servers/yt_dlp/sync"] = http.StatusForbidden
	err := w.run(Config{PortalServer: &PortalServer{Account: account, ID: "yt_dlp"}})
	if err == nil || !strings.Contains(err.Error(), "HTTP 403, codes [10021]") || strings.Contains(err.Error(), "secret") {
		t.Errorf("got %v", err)
	}
	if len(w.requests) != 20 {
		t.Errorf("got %d attempts", len(w.requests))
	}
	// Cloudflare can also refuse with a successful status.
	w = start(t)
	w.fail["POST /access/ai-controls/mcp/servers/yt_dlp/sync"] = http.StatusOK
	if err := w.run(Config{PortalServer: &PortalServer{Account: account, ID: "yt_dlp"}}); err == nil {
		t.Error("accepted an answer without success")
	}
}
