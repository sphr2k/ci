package updates

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/forge"
	"github.com/sphr2k/ci/internal/forge/forgetest"
)

func TestAnnounce(t *testing.T) {
	const dispatched = "https://api.github.com/repos/sphr2k/ci/actions/workflows/updates.yml/dispatches"
	for name, test := range map[string]struct {
		status int
		works  bool
	}{"started": {204, true}, "refused": {403, false}, "down": {502, false}} {
		server := &forgetest.Server{Grants: `[{"type":"github","request":{}}]`, Answer: func(r forgetest.Request) *http.Response {
			if r.URL == dispatched {
				return forgetest.Response(test.status, "")
			}
			return nil
		}}
		env := forgetest.Environment()
		client := forge.FromActions(func(name string) string { return env[name] }, io.Discard)
		client.Transport = server
		if err := Announce(t.Context(), client); (err == nil) != test.works {
			t.Errorf("%s: %v", name, err)
		}
		sent := server.Requests(dispatched)
		if len(sent) != 1 || sent[0].Method != "POST" || sent[0].Body != `{"ref":"main"}` || sent[0].Bearer == "" {
			t.Errorf("%s: sent %+v", name, sent)
		}
		if revoked := server.Requests("https://api.github.com/installation/token"); len(revoked) != 1 {
			t.Errorf("%s: the token was not revoked", name)
		}
	}
}

func TestUpdates(t *testing.T) {
	const repositories = "https://api.github.com/installation/repositories"
	bin := t.TempDir()
	// It stands for docker and shows how Renovate was started.
	script := "#!/bin/sh\necho \"$RENOVATE_REPOSITORIES with $RENOVATE_TOKEN:\" \"$@\" \"$RENOVATE_HOST_RULES\" \"$RENOVATE_SECRETS\"\nexit ${RESULT:-0}\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	start := func(list, cache string) (string, error) {
		server := &forgetest.Server{Grants: `[{"type":"github","request":{}},{"type":"doppler","request":{"project":"cloud","config":"prd_ci_updates"}}]`,
			Secrets: map[string]string{"DOCKER_HUB_USERNAME": "jan", "DOCKER_HUB_TOKEN": "hub-token"}, Answer: func(r forgetest.Request) *http.Response {
				switch {
				case !strings.HasPrefix(r.URL, repositories):
					return nil
				case r.Bearer != "secret-token":
					t.Error("asked without the token of Forge")
				case !strings.Contains(r.URL, "page=2"):
					return forgetest.Response(200, `{"repositories":[{"full_name":"o/public","private":false},{"full_name":"o/cloud","private":true}]}`, "Link", `<`+repositories+`?page=2>; rel="next"`)
				}
				return forgetest.Response(200, list)
			}}
		env := forgetest.Environment()
		client := forge.FromActions(func(name string) string { return env[name] }, io.Discard)
		client.Transport = server
		var out bytes.Buffer
		if cache != "" {
			err := Public(t.Context(), client, cache, &out, &out)
			return out.String(), err
		}
		err := Private(t.Context(), client, &out, &out)
		return out.String(), err
	}
	const more = `{"repositories":[{"full_name":"o/homelab","private":true}]}`
	out, err := start(more, "")
	if err != nil || !strings.HasPrefix(out, "o/cloud,o/homelab with secret-token: run") || strings.Contains(strings.ToLower(out), "cache") ||
		!strings.Contains(out, `[{"hostType":"docker","matchHost":"dhi.io","password":"hub-token","username":"jan"}] {"GITHUB_API_TOKEN":"secret-token"}`) {
		t.Errorf("private: %v\n%s", err, out)
	}
	cache := filepath.Join(t.TempDir(), "cache")
	restored := filepath.Join(cache, "renovate", "entry")
	if err := errors.Join(os.MkdirAll(filepath.Dir(restored), 0o700), os.WriteFile(restored, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	out, err = start(more, cache)
	if err != nil || !strings.HasPrefix(out, "o/public with secret-token: run") || !strings.Contains(out, cache+":/cache") || strings.Contains(out, "hub-token") {
		t.Errorf("public: %v\n%s", err, out)
	}
	for path, want := range map[string]os.FileMode{filepath.Dir(restored): 0o777, restored: 0o666} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v, %v", path, info.Mode(), err)
		}
	}
	t.Setenv("RESULT", "4")
	if _, err := start(more, ""); err == nil {
		t.Error("a skipped repository did not fail the run")
	}
}
