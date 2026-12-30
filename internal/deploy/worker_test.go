package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	serve   = "POST /workers/scripts/app/deployments"
	add     = "POST /workers/workers/worker-id/versions"
	login   = "POST /containers/registries/" + cloudflareRegistry + "/credentials"
	create  = "POST /containers/applications"
	rollout = "POST /containers/applications/app-id/rollouts"
)

// built is the package of the Worker app. The configuration can be changed.
func built(change func(config map[string]any, files map[string]string)) map[string]string {
	config := map[string]any{
		"name": "app", "compatibilityDate": "2026-01-01", "compatibilityFlags": []string{"nodejs_compat"},
		"manifest": map[string]any{"type": "complete", "mainModule": "index.js", "modules": map[string]any{
			"index.js": map[string]string{"type": "esm"}, "index.js.map": map[string]string{"type": "sourcemap"}, "lib/a.wasm": map[string]string{"type": "wasm"}}},
	}
	const root = ".cloudflare/output/v0/"
	files := map[string]string{
		root + "config.json":                          `{"buildContext":{"mode":"production","isPreview":false}}`,
		root + "workers/default/bundle/index.js":      "code",
		root + "workers/default/bundle/lib/a.wasm":    "wasm",
		root + "workers/default/bundle/index.js.map":  "map",
		"THIRD_PARTY_NOTICES.txt":                     "text",
		root + "workers/other/bundle/must-not-matter": "",
	}
	if change != nil {
		change(config, files)
	}
	text, err := json.Marshal(config)
	if err != nil {
		panic(err)
	}
	files[root+"workers/default/worker.config.json"] = string(text)
	return files
}

func exports(container bool) func(map[string]any, map[string]string) {
	return func(config map[string]any, _ map[string]string) {
		box := map[string]any{"type": "durable-object", "storage": "sqlite"}
		if container {
			box["container"] = map[string]any{"anything": true}
		}
		config["exports"] = map[string]any{"Box": box}
	}
}

// worker is the configuration for a package.
func (w *world) worker(files map[string]string) Config {
	return Config{Reference: w.release("ghcr.io/o/repo/app", workerPackage, files), Worker: &Worker{Account: account, Name: "app", ID: "worker-id",
		Bindings: []map[string]any{{"name": "KEY", "type": "secret_text", "text": "a-secret-value"}}, Health: &Health{URL: "https://app.example/"}}}
}

func (w *world) container(config *Config) (image string) {
	reference, digest := w.image("ghcr.io/o/repo/app-image", "linux/amd64")
	config.Worker.Container = &Container{Image: reference, Binding: "BOX", InstanceType: "lite", MaxInstances: 1}
	return cloudflareRegistry + "/" + account + "/app@" + digest
}

// serves answers for the versions that work. The service runs the newest deployment.
func (w *world) serves(versions ...string) {
	w.service = func(answer http.ResponseWriter, _ *http.Request) {
		if len(w.shares) == 0 || !slices.Contains(versions, w.shares[0][0].Version) {
			answer.WriteHeader(http.StatusInternalServerError)
		}
		_, _ = fmt.Fprint(answer, "text")
	}
}

func check(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

func TestWorker(t *testing.T) {
	for _, format := range []string{"v0", "v1"} {
		w := start(t)
		w.shares = [][]share{{{"old", 100}}}
		w.serves("v1")
		files := map[string]string{}
		for name, content := range built(nil) {
			files[strings.Replace(name, "/v0/", "/"+format+"/", 1)] = content
		}
		config := w.worker(files)
		if err := w.run(config); err != nil {
			t.Fatal(err)
		}
		_, digest, _ := strings.Cut(config.Reference, "@")
		check(t, "version", w.versions, []map[string]any{{
			"main_module": "index.js", "compatibility_date": "2026-01-01", "compatibility_flags": []any{"nodejs_compat"},
			"modules": []any{
				map[string]any{"name": "index.js", "content_type": "application/javascript+module", "content_base64": "Y29kZQ=="},
				map[string]any{"name": "lib/a.wasm", "content_type": "application/wasm", "content_base64": "d2FzbQ=="},
			},
			"bindings": []any{
				map[string]any{"name": "KEY", "type": "secret_text", "text": "a-secret-value"},
				map[string]any{"name": "MCP_OCI_DIGEST", "type": "plain_text", "text": digest},
			},
		}})
		check(t, "traffic", w.shares[0], []share{{"v1", 100}})
		check(t, "requests", w.requests, []string{add, serve})
		if strings.Contains(w.log.String(), "secret") || !strings.Contains(w.log.String(), "as version v1") {
			t.Errorf("logged %s", &w.log)
		}
	}
}

func TestWorkerRefuses(t *testing.T) {
	const bundle = ".cloudflare/output/v0/workers/default/bundle/"
	manifest := func(config map[string]any) map[string]any { return config["manifest"].(map[string]any) }
	for name, files := range map[string]map[string]string{
		"preview": built(func(_ map[string]any, files map[string]string) {
			files[".cloudflare/output/v0/config.json"] = `{"buildContext":{"mode":"production","isPreview":true}}`
		}),
		"development": built(func(_ map[string]any, files map[string]string) {
			files[".cloudflare/output/v0/config.json"] = `{"buildContext":{"mode":"development"}}`
		}),
		"other Worker":      built(func(config map[string]any, _ map[string]string) { config["name"] = "other" }),
		"incomplete":        built(func(config map[string]any, _ map[string]string) { manifest(config)["type"] = "partial" }),
		"missing module":    built(func(_ map[string]any, files map[string]string) { delete(files, bundle+"lib/a.wasm") }),
		"other entry point": built(func(config map[string]any, _ map[string]string) { manifest(config)["mainModule"] = "x.js" }),
		"other module": built(func(config map[string]any, files map[string]string) {
			manifest(config)["modules"].(map[string]any)["x"] = map[string]string{"type": "x"}
			files[bundle+"x"] = ""
		}),
		"other export": built(func(config map[string]any, _ map[string]string) {
			config["exports"] = map[string]any{"Box": map[string]any{"type": "durable-object", "storage": "kv"}}
		}),
		"larger export": built(func(config map[string]any, _ map[string]string) {
			config["exports"] = map[string]any{"Box": map[string]any{"type": "durable-object", "storage": "sqlite", "x": 1}}
		}),
		"container without a configuration": built(exports(true)),
		"other asset option": built(func(config map[string]any, files map[string]string) {
			config["assets"] = map[string]any{"x": 1}
			files[".cloudflare/output/v0/workers/default/assets/a.txt"] = "a"
		}),
		"no build output": {"a": "b"},
	} {
		w := start(t)
		if err := w.run(w.worker(files)); err == nil || len(w.requests) != 0 {
			t.Errorf("%s: wrote %v, %v", name, w.requests, err)
		}
	}
	for name, change := range map[string]func(*Worker){
		"reserved binding": func(w *Worker) { w.Bindings = []map[string]any{{"name": digestBinding}} },
		"nameless binding": func(w *Worker) { w.Bindings = []map[string]any{{"type": "x"}} },
		"invalid name":     func(w *Worker) { w.Name = "../x" },
		"invalid ID":       func(w *Worker) { w.ID = "../x" },
		"container without a class": func(w *Worker) {
			w.Container = &Container{Image: "ghcr.io/o/i@sha256:" + strings.Repeat("a", 64), Binding: "BOX", InstanceType: "lite", MaxInstances: 1}
		},
	} {
		w := start(t)
		config := w.worker(built(nil))
		change(config.Worker)
		if err := w.run(config); err == nil || len(w.requests) != 0 {
			t.Errorf("%s: wrote %v, %v", name, w.requests, err)
		}
	}
	w := start(t)
	config := w.worker(built(exports(true)))
	w.container(&config)
	config.Worker.Bindings = []map[string]any{{"name": "BOX", "type": "plain_text"}}
	if err := w.run(config); err == nil || len(w.requests) != 0 {
		t.Errorf("binding of the container: wrote %v, %v", w.requests, err)
	}
}

func TestWorkerGoesBack(t *testing.T) {
	w := start(t)
	w.shares = [][]share{{{"a", 90}, {"b", 10}}, {{"older", 100}}}
	w.serves("a")
	err := w.run(w.worker(built(nil)))
	if err == nil || !strings.Contains(err.Error(), "serves version a again") || strings.Contains(err.Error(), "secret") {
		t.Errorf("got %v", err)
	}
	check(t, "traffic", w.shares[:2], [][]share{{{"a", 90}, {"b", 10}}, {{"v1", 100}}})

	// A cancelled job still goes back.
	w = start(t)
	w.shares = [][]share{{{"a", 100}}}
	ctx, cancel := context.WithCancel(t.Context())
	w.service = func(answer http.ResponseWriter, _ *http.Request) {
		cancel()
		answer.WriteHeader(http.StatusInternalServerError)
	}
	if err := Run(ctx, w.environment(), w.worker(built(nil))); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	check(t, "traffic", w.shares[0], []share{{"a", 100}})

	// The first version has nothing to go back to.
	w = start(t)
	w.serves()
	if err := w.run(w.worker(built(nil))); err == nil || len(w.shares) != 1 {
		t.Errorf("got %v and %v", w.shares, err)
	}

	// A version that Cloudflare refuses never gets traffic.
	w = start(t)
	w.shares = [][]share{{{"a", 100}}}
	w.fail[add] = http.StatusBadRequest
	if err := w.run(w.worker(built(nil))); err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "10021") {
		t.Errorf("got %v", err)
	}
	check(t, "requests", w.requests, []string{add})

	w = start(t)
	w.shares = [][]share{{{"a", 100}}}
	w.fail[serve] = http.StatusBadRequest
	if err := w.run(w.worker(built(nil))); err == nil || !strings.Contains(err.Error(), "could not go back") {
		t.Errorf("got %v", err)
	}
}

func TestWorkerWithoutHealthCheck(t *testing.T) {
	w := start(t)
	config := w.worker(built(nil))
	config.Worker.Health = nil
	if err := w.run(config); err != nil {
		t.Error(err)
	}
}

func TestWorkerAssets(t *testing.T) {
	files := built(func(config map[string]any, files map[string]string) {
		config["assets"] = map[string]any{"runWorkerFirst": []string{"/api/*"}, "htmlHandling": "none", "notFoundHandling": "404-page"}
		for name, content := range map[string]string{"index.html": "page", "a/known.css": "known", "a/data.unknown-type": "raw", "font.woff2": "font"} {
			files[".cloudflare/output/v0/workers/default/assets/"+name] = content
		}
	})
	hash := func(content, extension string) string {
		sum := sha256.Sum256([]byte(content + extension))
		return hex.EncodeToString(sum[:])[:32]
	}
	w := start(t)
	w.serves("v1")
	w.wanted = []string{hash("page", ".html"), hash("raw", ".unknown-type"), hash("font", ".woff2")}
	if err := w.run(w.worker(files)); err != nil {
		t.Fatal(err)
	}
	// Only what Cloudflare asks for.
	check(t, "uploads", w.uploads, map[string]string{w.wanted[0]: "text/html; charset=utf-8 page", w.wanted[1]: "application/null raw", w.wanted[2]: "font/woff2 font"})
	check(t, "assets", w.versions[0]["assets"], any(map[string]any{"jwt": "done-token",
		"config": map[string]any{"run_worker_first": []any{"/api/*"}, "html_handling": "none", "not_found_handling": "404-page"}}))

	w = start(t)
	w.serves("v1")
	if err := w.run(w.worker(files)); err != nil {
		t.Fatal(err)
	}
	if jwt := w.versions[0]["assets"].(map[string]any)["jwt"]; jwt != "upload-token" || len(w.uploads) != 0 {
		t.Errorf("nothing to upload: got %v and %v", jwt, w.uploads)
	}

	w = start(t)
	w.wanted = []string{hash("other", ".html")}
	if err := w.run(w.worker(files)); err == nil || len(w.versions) != 0 {
		t.Errorf("unknown file: got %v", err)
	}
}

func TestFirstVersionCreatesTheNamespace(t *testing.T) {
	files := built(func(config map[string]any, files map[string]string) {
		exports(false)(config, files)
		files[".cloudflare/output/v0/workers/default/assets/a.txt"] = "a"
	})
	run := func(shares [][]share) *world {
		w := start(t)
		w.shares = shares
		w.serves("v1", "v2")
		config := w.worker(files)
		config.Worker.Bindings = []map[string]any{{"name": "BOX", "type": "durable_object_namespace", "class_name": "Box"}, {"name": "ASSETS", "type": "assets"}}
		if err := w.run(config); err != nil {
			t.Fatal(err)
		}
		return w
	}
	w := run(nil)
	check(t, "requests", w.requests[1:], []string{add, serve, add, serve})
	names := func(version map[string]any) (result []string) {
		for _, binding := range version["bindings"].([]any) {
			result = append(result, binding.(map[string]any)["name"].(string))
		}
		return result
	}
	check(t, "first bindings", names(w.versions[0]), []string{digestBinding})
	check(t, "bindings", names(w.versions[1]), []string{"BOX", "ASSETS", digestBinding})
	box := any(map[string]any{"Box": map[string]any{"type": "durable-object", "storage": "sqlite"}})
	if w.versions[0]["assets"] != nil || w.versions[1]["assets"] == nil || !reflect.DeepEqual(w.versions[0]["exports"], box) || !reflect.DeepEqual(w.versions[1]["exports"], box) {
		t.Errorf("got %v", w.versions)
	}
	check(t, "traffic", w.shares, [][]share{{{"v2", 100}}, {{"v1", 100}}})
	if w = run([][]share{{{"old", 100}}}); len(w.versions) != 1 {
		t.Errorf("a later version: got %v", w.versions)
	}
}

func running(image string) map[string]any {
	return map[string]any{"id": "app-id", "name": "app", "scheduling_policy": "default", "configuration": map[string]any{"image": image}}
}

func TestContainerIsUpdatedBeforeTheWorker(t *testing.T) {
	w := start(t)
	w.shares, w.application = [][]share{{{"old", 100}}}, running(oldImage)
	w.serves("v1")
	config := w.worker(built(exports(true)))
	image := w.container(&config)
	if err := w.run(config); err != nil {
		t.Fatal(err)
	}
	check(t, "requests", w.requests, []string{login, add, rollout, serve})
	check(t, "image", w.application["configuration"], any(map[string]any{"image": image}))
	check(t, "containers", w.versions[0]["containers"], any([]any{map[string]any{"class_name": "Box"}}))
	check(t, "binding", w.versions[0]["bindings"].([]any)[1], any(map[string]any{"name": "BOX", "type": "durable_object_namespace", "class_name": "Box"}))

	// The same image needs no rollout.
	w.requests = nil
	w.serves("v2")
	if err := w.run(config); err != nil {
		t.Fatal(err)
	}
	check(t, "requests", w.requests, []string{login, add, serve})
}

func TestContainerIsCreatedAfterTheWorker(t *testing.T) {
	for _, named := range []bool{true, false} {
		w := start(t)
		w.named = named
		if !named {
			w.namespaces = []map[string]any{
				{"id": strings.Repeat("0", 32), "script": "other", "class": "Box", "use_sqlite": true},
				{"id": strings.Repeat("1", 32), "script": "app", "class": "Other", "use_sqlite": true},
				{"id": namespace, "script": "app", "class": "Box", "use_sqlite": true},
			}
		}
		w.serves("v2")
		config := w.worker(built(exports(true)))
		image := w.container(&config)
		if err := w.run(config); err != nil {
			t.Fatal(err)
		}
		check(t, "requests", w.requests, []string{login, add, serve, add, serve, create})
		if w.versions[0]["containers"] != nil || w.versions[1]["containers"] == nil {
			t.Errorf("got %v", w.versions)
		}
		check(t, "application", w.application, map[string]any{"id": "app-id", "name": "app", "scheduling_policy": "default", "instances": 0.0, "max_instances": 1.0,
			"configuration": map[string]any{"image": image, "instance_type": "lite"}, "durable_objects": map[string]any{"namespace_id": namespace}})
	}
	w := start(t)
	config := w.worker(built(exports(true)))
	w.container(&config)
	if err := w.run(config); err == nil || w.application != nil {
		t.Errorf("no namespace: got %v", err)
	}
}

func TestContainerGoesBack(t *testing.T) {
	w := start(t)
	w.shares, w.application = [][]share{{{"old", 100}}}, running(oldImage)
	w.serves("old")
	config := w.worker(built(exports(true)))
	w.container(&config)
	if err := w.run(config); err == nil || !strings.Contains(err.Error(), "serves version old again") {
		t.Errorf("got %v", err)
	}
	check(t, "requests", w.requests, []string{login, add, rollout, serve, rollout, serve})
	check(t, "image", w.application["configuration"], any(map[string]any{"image": oldImage}))
	check(t, "traffic", w.shares[0], []share{{"old", 100}})
}

func TestContainerRefuses(t *testing.T) {
	for name, change := range map[string]func(*world, *Container){
		"other platform":     func(w *world, c *Container) { c.Image, _ = w.image("ghcr.io/o/repo/app-image", "linux/arm64") },
		"tag":                func(_ *world, c *Container) { c.Image = "ghcr.io/o/repo/app-image:v1" },
		"no binding":         func(_ *world, c *Container) { c.Binding = "" },
		"no instance type":   func(_ *world, c *Container) { c.InstanceType = "" },
		"no instances":       func(_ *world, c *Container) { c.MaxInstances = 0 },
		"no login":           func(w *world, _ *Container) { w.fail[login] = http.StatusForbidden },
		"other application":  func(w *world, _ *Container) { w.application["name"] = "other" },
		"other scheduling":   func(w *world, _ *Container) { w.application["scheduling_policy"] = "other" },
		"rollout is active":  func(w *world, _ *Container) { w.application["active_rollout_id"] = "other" },
		"rollout is refused": func(w *world, _ *Container) { w.fail[rollout] = http.StatusBadRequest },
		"rollout is stuck":   func(w *world, _ *Container) { w.stuck = true },
	} {
		w := start(t)
		w.shares, w.application = [][]share{{{"old", 100}}}, running(oldImage)
		w.serves("v1")
		config := w.worker(built(exports(true)))
		w.container(&config)
		change(w, config.Worker.Container)
		if err := w.run(config); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if slices.ContainsFunc(w.shares, func(shares []share) bool { return shares[0].Version == "v1" }) {
			t.Errorf("%s: the new version got traffic", name)
		}
	}
}
