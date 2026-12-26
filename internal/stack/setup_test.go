package stack

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/sphr2k/ci/internal/forge"
	"github.com/sphr2k/ci/internal/forge/forgetest"
)

const example = `{
  "setup": {
    "secrets": {"TF_VAR_import_url": "IMPORT_URL", "ACCESS_ID": "ACCESS_ID"},
    "secretMaps": {
      "TF_VAR_scoped": {"names": ["ACCESS_ID"], "references": {"file": "config/portal.yaml", "fields": ["env", "tokenEnv", "X-Client-Id"]}}
    },
    "applyEnv": ["GH_TOKEN"],
    "applyLeases": [{"type": "cloudflare-r2", "r2Prefix": "index/", "env": {"AWS_ACCESS_KEY_ID": "INDEX_ACCESS_KEY_ID",
      "AWS_SECRET_ACCESS_KEY": "INDEX_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN": "INDEX_SESSION_TOKEN"}}]
  }
}`

const portal = `
servers:
  - id: one
    auth: {type: bearer, tokenEnv: ONE_TOKEN}
    vars:
      URL: {env: SHARED}
      OTHER: {env: "SHARED"}
    headers:
      X-Client-Id: CLIENT_ID
    note: {name: NOT_A_FIELD, env: lower-case}
    # env: COMMENTED_OUT
`

const grants = `[{"type":"doppler","request":{"project":"p","config":"c"}},
  {"type":"cloudflare-r2","request":{"r2":{"prefix":"example/"}}},{"type":"cloudflare-r2","request":{"r2":{"prefix":"index/"}}}]`

func directory(config, references string) fstest.MapFS {
	return fstest.MapFS{"stack.json": {Data: []byte(config)}, "config/portal.yaml": {Data: []byte(references)}}
}

func values() map[string]string {
	return map[string]string{"IMPORT_URL": "https://example.test/?a=1&b=2", "ACCESS_ID": "id", "ONE_TOKEN": "quote\" and\nline",
		"SHARED": "shared", "CLIENT_ID": "client", "UNUSED": "canary"}
}

func resolve(t *testing.T, server *forgetest.Server, files fs.FS, apply bool) (map[string]string, string, error) {
	t.Helper()
	config, err := ReadConfig(files)
	if err != nil {
		return nil, "", err
	}
	environment := forgetest.Environment()
	var log bytes.Buffer
	client := forge.FromActions(func(name string) string { return environment[name] }, &log)
	client.Transport = server
	result, err := config.Setup.Resolve(t.Context(), client, files, apply, "job-token")
	return result, log.String(), err
}

func TestResolve(t *testing.T) {
	plan := []string{"ACCESS_ID", "TF_VAR_import_url", "TF_VAR_scoped"}
	for apply, want := range map[bool][]string{
		false: plan,
		true:  {"ACCESS_ID", "GH_TOKEN", "INDEX_ACCESS_KEY_ID", "INDEX_SECRET_ACCESS_KEY", "INDEX_SESSION_TOKEN", "TF_VAR_import_url", "TF_VAR_scoped"},
	} {
		server := &forgetest.Server{Grants: grants, Secrets: values()}
		got, log, err := resolve(t, server, directory(example, portal), apply)
		if err != nil {
			t.Fatal(err)
		}
		if names := slices.Sorted(maps.Keys(got)); !slices.Equal(names, want) {
			t.Errorf("apply %t: got %q", apply, names)
		}
		if got["TF_VAR_import_url"] != values()["IMPORT_URL"] || got["ACCESS_ID"] != "id" {
			t.Errorf("got %q", got)
		}
		var scoped map[string]string
		if err := json.Unmarshal([]byte(got["TF_VAR_scoped"]), &scoped); err != nil {
			t.Fatal(err)
		}
		all := values()
		if !maps.Equal(scoped, map[string]string{"ACCESS_ID": "id", "ONE_TOKEN": all["ONE_TOKEN"], "SHARED": "shared", "CLIENT_ID": "client"}) {
			t.Errorf("got object %q", scoped)
		}
		// One exchange, and only the selected names are asked for.
		if read := server.Requests("https://api.doppler.com/"); len(read) != 1 || !strings.Contains(read[0].URL, "secrets=ACCESS_ID%2CCLIENT_ID%2CIMPORT_URL%2CONE_TOKEN%2CSHARED") {
			t.Errorf("got %+v", read)
		}
		if leased := len(server.Requests(forgetest.Origin + "/v1/sts/cloudflare/r2")); leased != map[bool]int{false: 0, true: 1}[apply] {
			t.Errorf("apply %t: %d R2 leases", apply, leased)
		}
		for _, value := range []string{"id", `quote" and`, "line", "https://example.test/?a=1&b=2", got["TF_VAR_scoped"]} {
			if !strings.Contains(log, "::add-mask::"+value+"\n") {
				t.Errorf("%q is not masked", value)
			}
		}
		if apply && (got["GH_TOKEN"] != "job-token" || got["INDEX_SESSION_TOKEN"] != "secret-session_token") {
			t.Errorf("got %q", got)
		}
		if _, leaked := got["DOPPLER_TOKEN"]; leaked {
			t.Error("the Doppler token is passed on")
		}
	}
}

func TestAChangedReferenceChangesTheSelection(t *testing.T) {
	server := &forgetest.Server{Grants: grants, Secrets: map[string]string{"IMPORT_URL": "a", "ACCESS_ID": "b", "NEW_TOKEN": "c"}}
	got, _, err := resolve(t, server, directory(example, "auth: &a {tokenEnv: &name NEW_TOKEN}\nother: {env: *name}\n"), false)
	if err != nil || got["TF_VAR_scoped"] != `{"ACCESS_ID":"b","NEW_TOKEN":"c"}` {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestResolveFailsAsAWhole(t *testing.T) {
	without := func(name, value string) map[string]string {
		result := values()
		result[name] = value
		return result
	}
	missing := values()
	delete(missing, "SHARED")
	for name, test := range map[string]struct {
		server *forgetest.Server
		portal string
		want   string
	}{
		"missing secret": {&forgetest.Server{Grants: grants, Secrets: missing}, portal, "missing or empty: SHARED"},
		"empty secret":   {&forgetest.Server{Grants: grants, Secrets: without("IMPORT_URL", "")}, portal, "missing or empty: IMPORT_URL"},
		"no Doppler":     {&forgetest.Server{Grants: "[]"}, portal, "granted nothing"},
		"denied": {&forgetest.Server{Answer: func(r forgetest.Request) *http.Response {
			if strings.HasPrefix(r.URL, forgetest.Origin) {
				return forgetest.Response(403, `{"error":"permission_denied"}`)
			}
			return nil
		}}, portal, "permission_denied"},
		"no R2 directory": {&forgetest.Server{Grants: `[{"type":"doppler","request":{"project":"p","config":"c"}},{"type":"cloudflare-r2","request":{"r2":{"prefix":"example/"}}}]`,
			Secrets: values()}, portal, "nothing of the requested kind"},
		"invalid YAML": {&forgetest.Server{}, "a: [", "config/portal.yaml"},
		"no reference": {&forgetest.Server{}, "a: b", "references no secret"},
	} {
		got, _, err := resolve(t, test.server, directory(example, test.portal), true)
		if err == nil || !strings.Contains(err.Error(), test.want) || got != nil {
			t.Errorf("%s: %q, %v", name, got, err)
		}
		if err != nil && strings.Contains(err.Error(), "quote") {
			t.Errorf("%s: the error shows a secret", name)
		}
	}
}

func TestReadConfigRefuses(t *testing.T) {
	lease := `{"setup":{"applyLeases":[{"type":"cloudflare-r2","r2Prefix":"%","env":{"AWS_ACCESS_KEY_ID":"A","AWS_SECRET_ACCESS_KEY":"B","AWS_SESSION_TOKEN":"C"}}]}}`
	for config, want := range map[string]string{
		`{"setup":{"secret":{}}}`: "unknown field",
		`{"other":1}`:             "unknown field",
		`{} {}`:                   "after the object",
		`{"setup":{"secrets":{"TF_VAR_a":"A","TF_VAR_a":"B"}}}`:                                                "duplicate key",
		`{"setup":{"secrets":{"TF_VAR_a":"a"}}}`:                                                               "invalid secret name",
		`{"setup":{"secrets":{"A":"A"},"secretMaps":{"A":{"names":["B"]}}}}`:                                   "set twice",
		`{"setup":{"secretMaps":{"TF_VAR_a":{}}}}`:                                                             "selects no secret",
		`{"setup":{"secretMaps":{"TF_VAR_a":{"names":["A","A"]}}}}`:                                            "repeated",
		`{"setup":{"secretMaps":{"TF_VAR_a":{"references":{"file":"../a.yaml","fields":["a"]}}}}}`:             "references need",
		`{"setup":{"applyEnv":["DOPPLER_TOKEN"]}}`:                                                             "applyEnv supports only",
		`{"setup":{"applyLeases":[{"type":"github","r2Prefix":"a/","env":{}}]}}`:                               "applyLeases supports only",
		`{"setup":{"applyLeases":[{"type":"cloudflare-r2","r2Prefix":"a/","env":{"AWS_ACCESS_KEY_ID":"A"}}]}}`: "has to name",
		strings.Replace(lease, "%", "", 1):                                                                     "applyLeases supports only",
		strings.Replace(lease, "%", "../a/", 1):                                                                "applyLeases supports only",
	} {
		if _, err := ReadConfig(fstest.MapFS{"stack.json": {Data: []byte(config)}}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", config, err, want)
		}
	}
	for _, name := range []string{"PATH", "GH_TOKEN", "GITHUB_ENV", "AWS_PROFILE", "TF_CLI_ARGS", "TOFU_PLAN_PASSPHRASE", "LD_PRELOAD", "BASH_ENV",
		"PYTHONPATH", "HTTPS_PROXY", "CLOUDFLARE_API_TOKEN", "FORGE_STACK", "lower", "TF_VAR_", "TF_VAR_a b", ""} {
		config, _ := json.Marshal(map[string]any{"setup": map[string]any{"secrets": map[string]string{name: "A"}}})
		if _, err := ReadConfig(fstest.MapFS{"stack.json": {Data: config}}); err == nil {
			t.Errorf("a stack may set %q", name)
		}
	}
}

func TestTheFormerHookNeedsADeclaration(t *testing.T) {
	hook := &fstest.MapFile{Data: []byte("raise SystemExit")}
	if _, err := ReadConfig(fstest.MapFS{"setup.py": hook}); err == nil || !strings.Contains(err.Error(), "setup.py is not supported") {
		t.Error(err)
	}
	// While the former workflow still runs the hook, a stack has both.
	files := directory(example, portal)
	files["setup.py"] = hook
	if config, err := ReadConfig(files); err != nil || config.Setup == nil {
		t.Error(err)
	}
	if config, err := ReadConfig(fstest.MapFS{}); err != nil || config.Setup != nil {
		t.Error("a stack without differences:", err)
	}
}
