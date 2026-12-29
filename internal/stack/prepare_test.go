package stack

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/forge"
	"github.com/sphr2k/ci/internal/forge/forgetest"
)

func TestPrepare(t *testing.T) {
	for name, test := range map[string]struct {
		config string
		apply  bool
		broken bool // the release is not signed
		want   string
	}{
		"plan":                     {config: `{"portalConfig":"config/portal.yaml","cliConfig":"delivery/x.tfrc"}`},
		"plan of an unfit release": {config: `{"portalConfig":"config/portal.yaml"}`, broken: true, want: "not signed"},
		"apply does not check it":  {config: `{"portalConfig":"config/portal.yaml"}`, apply: true, broken: true},
		"setup with a variable of CI": {config: `{"portalConfig":"config/portal.yaml","setup":{"secrets":{"TF_VAR_worker_references":"A"}}}`,
			want: "belongs to CI"},
	} {
		s := published(t)
		root, _ := deploymentOf(s)
		root["stacks/gateway/stack.json"], root["stacks/shared.tf"], root["stacks/gateway/tofu/main.tf"] = file(test.config), file("backend"), file("")
		if test.broken {
			s.err = errors.New("not signed")
		}
		directory := t.TempDir()
		if err := os.CopyFS(directory, root); err != nil {
			t.Fatal(err)
		}
		env := forgetest.Environment()
		client := forge.FromActions(func(name string) string { return env[name] }, io.Discard)
		client.Transport = &forgetest.Server{Grants: grants, Secrets: map[string]string{"A": "a"}}
		p := Preparation{Directory: directory, Name: "gateway", Apply: test.apply, Client: client}
		if !test.apply {
			p.Records = s
		}
		got, err := p.Prepare(t.Context())
		if test.want != "" {
			if err == nil || got != nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("%s: got %v, %v", name, got, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if text, err := os.ReadFile(filepath.Join(directory, "stacks/gateway/tofu/shared.tf")); err != nil || string(text) != "backend" {
			t.Errorf("%s: got %q, %v", name, text, err)
		}
		want := map[string]string{"TF_CLI_ARGS_init": "-backend-config=key=gateway/terraform.tfstate"}
		if !test.apply {
			references := map[string]string{}
			for name, artifact := range s.release.Artifacts {
				references[name] = artifact.Repository + "@" + artifact.Digest
			}
			text, _ := json.Marshal(references)
			want["TF_VAR_worker_references"], want["TF_CLI_CONFIG_FILE"] = string(text), filepath.Join(directory, "delivery/x.tfrc")
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s: got %v", name, got)
		}
	}
}
