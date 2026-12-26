package stack

import (
	"slices"
	"testing"

	"github.com/sphr2k/ci/internal/gittest"
	"github.com/sphr2k/ci/internal/source"
)

func fixture() map[string]*string {
	return gittest.Files(
		"stacks/network/tofu/main.tf", "", "stacks/network/stack.json", `{"cliConfig": "delivery/provider.tfrc"}`,
		"stacks/gateway/tofu/main.tf", "", "stacks/gateway/stack.json", `{"setup": {"applyEnv": ["GH_TOKEN"]}}`, "stacks/gateway/config/portal.yaml", "",
		"stacks/feed/tofu/main.tf", "module \"worker\" {\n  source  = \"../../../modules/worker\"\n}\n", "stacks/feed/release-pin.json", "{}",
		"stacks/backend.tf", "terraform {}", "stacks/provider.tf", "provider {}",
		"modules/worker/main.tf", "module \"base\" {\n  source = \"../base\"\n}\nx = { source = \"example/provider\" }\n",
		"modules/base/main.tf", "", "modules/unused/main.tf", "", "delivery/deploy.py", "", "delivery/provider.tfrc", "", "README.md", "")
}

func selected(t *testing.T, files map[string]*string) Selection {
	t.Helper()
	repo := gittest.New(t)
	base := repo.Commit("base", fixture())
	head := repo.Commit("change", files)
	opened, err := source.Open(repo.Directory)
	if err != nil {
		t.Fatal(err)
	}
	result, err := Select(opened, base, head)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestSelect(t *testing.T) {
	all := []string{"feed", "gateway", "network"}
	deleted := func(files ...string) map[string]*string {
		result := map[string]*string{}
		for _, file := range files {
			result[file] = nil
		}
		return result
	}
	renamed := deleted("stacks/provider.tf")
	renamed["stacks/providers.tf"] = fixture()["stacks/provider.tf"]
	withoutModule := gittest.Files("stacks/feed/tofu/main.tf", "")
	withoutModule["modules/worker/main.tf"], withoutModule["modules/base/main.tf"] = nil, nil
	moved := deleted("stacks/network/tofu/main.tf", "stacks/network/stack.json")
	moved["stacks/net/tofu/main.tf"] = fixture()["stacks/network/tofu/main.tf"]
	for _, test := range []struct {
		name    string
		files   map[string]*string
		stacks  []string
		removed []string
	}{
		{"root", gittest.Files("stacks/network/tofu/main.tf", "a"), []string{"network"}, nil},
		{"configuration", gittest.Files("stacks/gateway/config/portal.yaml", "a"), []string{"gateway"}, nil},
		{"module", gittest.Files("modules/worker/main.tf", "a"), []string{"feed"}, nil},
		{"module of a module", gittest.Files("modules/base/main.tf", "a"), []string{"feed"}, nil},
		{"rollout scripts", gittest.Files("delivery/deploy.py", "a"), []string{"feed", "gateway"}, nil},
		{"CLI configuration", gittest.Files("delivery/provider.tfrc", "a"), all, nil},
		{"shared file", gittest.Files("stacks/backend.tf", "a"), all, nil},
		{"caller", gittest.Files(".github/workflows/ci.yml", "a"), all, nil},
		{"new stack", gittest.Files("stacks/new/tofu/main.tf", "a"), []string{"new"}, nil},
		// https://github.com/sphr2k/ci/issues/292
		{"deleted shared file", deleted("stacks/provider.tf"), all, nil},
		{"renamed shared file", renamed, all, nil},
		{"deleted module and its use", withoutModule, []string{"feed"}, nil},
		{"deleted module that is still used", deleted("modules/base/main.tf"), []string{"feed"}, nil},
		{"dropped CLI configuration", map[string]*string{"stacks/network/stack.json": nil, "delivery/provider.tfrc": nil}, all, nil},
		{"removed stack", deleted("stacks/network/tofu/main.tf", "stacks/network/stack.json"), nil, []string{"network"}},
		{"removed root with files left", deleted("stacks/network/tofu/main.tf"), nil, []string{"network"}},
		{"renamed stack", moved, []string{"net"}, []string{"network"}},
		{"unrelated files", gittest.Files("README.md", "a", "modules/unused/main.tf", "a", "stacks/network-old/README.md", "a"), nil, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := selected(t, test.files); !slices.Equal(got.Stacks, test.stacks) || !slices.Equal(got.Removed, test.removed) {
				t.Errorf("got %+v, want %v, removed %v", got, test.stacks, test.removed)
			}
		})
	}
}
