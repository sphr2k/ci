package deploy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Worker is a Cloudflare Worker. Something else owns it with its routes and triggers. A deployment only adds a version and
// sends all traffic to it.
type Worker struct {
	Account string `json:"account"`
	Name    string `json:"name"`
	ID      string `json:"id"`
	// Bindings have the form of the Cloudflare API. MCP_OCI_DIGEST is added with the digest of the component.
	Bindings  []map[string]any `json:"bindings"`
	Container *Container       `json:"container"`
	// Health is optional. Without a public address, there is only Cloudflare's own check of the start.
	Health *Health `json:"health"`
}

const digestBinding = "MCP_OCI_DIGEST"

var (
	workerName  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	outputPath  = regexp.MustCompile(`^\.cloudflare/output/v[01]/`)
	moduleTypes = map[string]string{
		"esm": "application/javascript+module", "python": "text/x-python", "python-requirement": "text/x-python-requirement",
		"data": "application/octet-stream", "wasm": "application/wasm",
	}
)

func (*Worker) accepts() string { return workerPackage }

// version is what Cloudflare gets.
type version struct {
	MainModule         string            `json:"main_module"`
	Modules            []module          `json:"modules"`
	CompatibilityDate  string            `json:"compatibility_date"`
	CompatibilityFlags []string          `json:"compatibility_flags"`
	Bindings           []map[string]any  `json:"bindings"`
	Exports            map[string]export `json:"exports,omitempty"`
	Containers         []class           `json:"containers,omitempty"`
	Assets             *assets           `json:"assets,omitempty"`
}

type module struct {
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	Content     []byte `json:"content_base64"`
}

type export struct {
	Type    string `json:"type"`
	Storage string `json:"storage"`
}

type class struct {
	Name string `json:"class_name"`
}

type assets struct {
	JWT    string         `json:"jwt"`
	Config map[string]any `json:"config"`
}

// output is the build output of `cf build` in the package.
type output struct {
	Name               string
	CompatibilityDate  string
	CompatibilityFlags []string
	Manifest           struct {
		Type       string
		MainModule string
		Modules    map[string]struct{ Type string }
	}
	Exports map[string]map[string]any
	Assets  map[string]any
	files   map[string][]byte
}

func readOutput(c component) (output, error) {
	var result output
	files := map[string][]byte{}
	for name, content := range c.files {
		if found := outputPath.FindString(name); found != "" {
			files[strings.TrimPrefix(name, found)] = content
		}
	}
	var root struct {
		BuildContext struct {
			Mode      string
			IsPreview bool
		}
	}
	if err := errors.Join(json.Unmarshal(files["config.json"], &root), json.Unmarshal(files["workers/default/worker.config.json"], &result)); err != nil {
		return result, fmt.Errorf("build output: %w", err)
	}
	if root.BuildContext.Mode != "production" || root.BuildContext.IsPreview {
		return result, errors.New("the package is no production build")
	}
	if result.Name != c.name || result.Manifest.Type != "complete" {
		return result, fmt.Errorf("the package contains the Worker %q instead of %s", result.Name, c.name)
	}
	result.files = map[string][]byte{}
	for name, content := range files {
		if inside, found := strings.CutPrefix(name, "workers/default/"); found {
			result.files[inside] = content
		}
	}
	return result, nil
}

func (w *Worker) version(o output, digest string) (version, error) {
	result := version{MainModule: o.Manifest.MainModule, CompatibilityDate: o.CompatibilityDate, CompatibilityFlags: append([]string{}, o.CompatibilityFlags...),
		Bindings: append([]map[string]any{}, w.Bindings...)}
	for _, name := range slices.Sorted(maps.Keys(o.Manifest.Modules)) {
		kind := o.Manifest.Modules[name].Type
		if kind == "sourcemap" && name != result.MainModule {
			continue
		}
		content, exists := o.files["bundle/"+name]
		if moduleTypes[kind] == "" || !exists {
			return result, fmt.Errorf("the module %s is missing or has the unsupported type %s", name, kind)
		}
		result.Modules = append(result.Modules, module{name, moduleTypes[kind], content})
	}
	if !slices.ContainsFunc(result.Modules, func(m module) bool { return m.Name == result.MainModule }) {
		return result, errors.New("the entry point of the Worker is missing")
	}
	for _, name := range slices.Sorted(maps.Keys(o.Exports)) {
		fields := maps.Clone(o.Exports[name])
		_, contained := fields["container"]
		delete(fields, "container")
		if len(fields) != 2 || fields["type"] != "durable-object" || fields["storage"] != "sqlite" {
			return result, fmt.Errorf("unsupported export %s", name)
		}
		if result.Exports == nil {
			result.Exports = map[string]export{}
		}
		result.Exports[name] = export{"durable-object", "sqlite"}
		if contained {
			result.Containers = append(result.Containers, class{name})
		}
	}
	reserved := []string{digestBinding}
	switch {
	case w.Container == nil && len(result.Containers) > 0:
		return result, fmt.Errorf("the Worker has the container %s, but the configuration has none", result.Containers[0].Name)
	case w.Container != nil && len(result.Containers) != 1:
		return result, fmt.Errorf("expected one container in the Worker, found %d", len(result.Containers))
	case w.Container != nil:
		reserved = append(reserved, w.Container.Binding)
		result.Bindings = append(result.Bindings, w.Container.binding(result.Containers[0].Name))
	}
	for _, binding := range w.Bindings {
		if name, _ := binding["name"].(string); name == "" || slices.Contains(reserved, name) {
			return result, fmt.Errorf("the binding %q has no name or a reserved one", name)
		}
	}
	result.Bindings = append(result.Bindings, map[string]any{"name": digestBinding, "type": "plain_text", "text": digest})
	return result, nil
}

// webTypes are the types that Go does not know by itself. Whether it finds them depends on the machine.
var webTypes = map[string]string{".mov": "video/quicktime", ".webmanifest": "application/manifest+json", ".woff2": "font/woff2"}

var assetOptions = map[string]string{"runWorkerFirst": "run_worker_first", "htmlHandling": "html_handling", "notFoundHandling": "not_found_handling"}

// uploadAssets sends the static files that Cloudflare does not have yet.
func (w *Worker) uploadAssets(ctx context.Context, api cloudflare, o output) (*assets, error) {
	type entry struct {
		Hash string `json:"hash"`
		Size int    `json:"size"`
	}
	manifest, names := map[string]entry{}, map[string]string{}
	for name, content := range o.files {
		if inside, found := strings.CutPrefix(name, "assets/"); found {
			// Cloudflare stores the content type with the hash, so the extension is part of it.
			sum := sha256.Sum256(append(slices.Clone(content), path.Ext(inside)...))
			hash := hex.EncodeToString(sum[:])[:32]
			manifest["/"+inside], names[hash] = entry{hash, len(content)}, name
		}
	}
	if len(manifest) == 0 {
		return nil, nil
	}
	result := assets{Config: map[string]any{}}
	for option, value := range o.Assets {
		if assetOptions[option] == "" {
			return nil, fmt.Errorf("unsupported option %s of the assets", option)
		}
		result.Config[assetOptions[option]] = value
	}
	var session struct {
		JWT     string
		Buckets [][]string
	}
	if err := api.call(ctx, http.MethodPost, "/workers/scripts/"+w.Name+"/assets-upload-session", map[string]any{"manifest": manifest}, &session); err != nil {
		return nil, err
	}
	result.JWT = session.JWT
	for _, bucket := range session.Buckets {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for _, hash := range bucket {
			name, known := names[hash]
			if !known {
				return nil, errors.New("unknown asset requested by Cloudflare")
			}
			// Without a type, Cloudflare serves the file without one.
			kind := cmp.Or(webTypes[path.Ext(name)], mime.TypeByExtension(path.Ext(name)), "application/null")
			part, err := form.CreatePart(textproto.MIMEHeader{"Content-Disposition": {fmt.Sprintf(`form-data; name="%s"; filename="%[1]s"`, hash)}, "Content-Type": {kind}})
			if err != nil {
				return nil, err
			}
			if _, err := part.Write([]byte(base64.StdEncoding.EncodeToString(o.files[name]))); err != nil {
				return nil, err
			}
		}
		if err := form.Close(); err != nil {
			return nil, err
		}
		var done struct{ JWT string }
		if err := api.send(ctx, http.MethodPost, "/workers/assets/upload?base64=true", form.FormDataContentType(), session.JWT, body.Bytes(), &done); err != nil {
			return nil, err
		}
		if done.JWT != "" {
			result.JWT = done.JWT
		}
	}
	return &result, nil
}

// share is a part of the traffic.
type share struct {
	Version    string  `json:"version_id"`
	Percentage float64 `json:"percentage"`
}

// deploy uploads a version and sends all traffic to it. If it is not healthy, the previous version returns.
func (w *Worker) deploy(ctx context.Context, e Environment, c component) error {
	api, err := e.cloudflare(w.Account)
	if err != nil {
		return err
	}
	if !workerName.MatchString(w.Name) || !workerName.MatchString(w.ID) {
		return errors.New("invalid name or ID of the Worker")
	}
	o, err := readOutput(c)
	if err != nil {
		return err
	}
	payload, err := w.version(o, c.digest)
	if err != nil {
		return err
	}
	if payload.Assets, err = w.uploadAssets(ctx, api, o); err != nil {
		return err
	}
	var image, previousImage string
	if w.Container != nil {
		if image, err = w.Container.copy(ctx, api, w.Name); err != nil {
			return fmt.Errorf("image of the container: %w", err)
		}
	}
	versions, deployments := "/workers/workers/"+w.ID+"/versions", "/workers/scripts/"+w.Name+"/deployments"
	serve := func(ctx context.Context, shares []share) error {
		return api.call(ctx, http.MethodPost, deployments, map[string]any{"strategy": "percentage", "versions": shares}, nil)
	}
	// The first deployment in the list serves the traffic.
	var history struct{ Deployments []struct{ Versions []share } }
	if err := api.call(ctx, http.MethodGet, deployments, nil, &history); err != nil {
		return err
	}
	var previous []share
	if len(history.Deployments) > 0 {
		previous = history.Deployments[0].Versions
		if w.Container != nil {
			if previousImage, err = w.Container.active(ctx, api, w.Name); err != nil {
				return err
			}
		}
	}
	upload := func(v version) (result struct {
		ID       string
		Bindings []map[string]any
	}, err error) {
		err = api.call(ctx, http.MethodPost, versions, v, &result)
		if err == nil && result.ID == "" {
			err = errors.New("no version returned by Cloudflare")
		}
		return result, err
	}
	// Cloudflare 100406: a version cannot bind a namespace that only exists in its own exports. A first version without the
	// bindings creates it.
	if len(payload.Exports) > 0 && len(history.Deployments) == 0 {
		initial := payload
		initial.Containers, initial.Assets = nil, nil
		initial.Bindings = slices.DeleteFunc(slices.Clone(payload.Bindings), func(binding map[string]any) bool {
			return binding["type"] == "durable_object_namespace" || binding["type"] == "assets"
		})
		first, err := upload(initial)
		if err != nil {
			return err
		}
		if err := serve(ctx, []share{{first.ID, 100}}); err != nil {
			return err
		}
	}
	uploaded, err := upload(payload)
	if err != nil {
		return err
	}
	activate := func(ctx context.Context) error { return serve(ctx, []share{{uploaded.ID, 100}}) }
	live := func() error {
		if w.Container == nil {
			err = activate(ctx)
		} else {
			err = w.Container.link(ctx, api, w.Name, payload.Containers[0].Name, image, uploaded.Bindings, activate)
		}
		if err != nil {
			return err
		}
		return w.healthy(ctx, e)
	}
	if err := live(); err != nil {
		if len(previous) == 0 {
			return err
		}
		// Also if the job is cancelled: a version that nobody has seen working must not keep the traffic.
		ctx := context.WithoutCancel(ctx)
		back := func(ctx context.Context) error { return serve(ctx, previous) }
		var failed error
		if previousImage != "" {
			failed = w.Container.link(ctx, api, w.Name, payload.Containers[0].Name, previousImage, nil, back)
		} else {
			failed = back(ctx)
		}
		if failed != nil {
			return errors.Join(fmt.Errorf("%s is not healthy with %.19s: %w", w.Name, c.digest, err), fmt.Errorf("it could not go back: %w", failed))
		}
		return fmt.Errorf("%s is not healthy with %.19s and serves version %s again: %w", w.Name, c.digest, previous[0].Version, err)
	}
	_, _ = fmt.Fprintf(e.Log, "%s serves %.19s as version %s\n", w.Name, c.digest, uploaded.ID)
	return nil
}

func (w *Worker) healthy(ctx context.Context, e Environment) error {
	if w.Health == nil {
		return nil
	}
	for attempt := 0; ; attempt++ {
		err := w.Health.check(ctx, e)
		if err == nil || attempt == 5 {
			return err
		}
		if err := e.sleep(ctx, 10); err != nil {
			return err
		}
	}
}
