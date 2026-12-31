package product

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func read(t *testing.T, repository, settings string, files ...string) []Product {
	t.Helper()
	products, err := Read(repository, settings, files)
	if err != nil {
		t.Fatal(err)
	}
	return products
}

func targets(p Product) (result []string) {
	for _, target := range p.Targets {
		result = append(result, target.Kind+" "+target.Name+" "+target.Path)
	}
	return result
}

func TestPlatform(t *testing.T) {
	settings, err := os.ReadFile("../../contracts/testdata/platform-6eb8b09/product.toml")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range read(t, "sphr2k/platform", string(settings), "projects/kairos/docker-bake.hcl") {
		got = append(got, p.Tag("v1.0.0")+": "+strings.Join(targets(p), ", "))
	}
	want := []string{
		"cloudflare-provider/v1.0.0: provider terraform-provider-cloudflare projects/cloudflare-provider",
		"forge/v1.0.0: image forge ./cmd/forge",
		"platform/v1.0.0: cli platformctl ./cmd/platformctl, image platform-operator ./cmd/platform-operator, image platform-agent ./cmd/platform-agent",
		"quadlet-provider/v1.0.0: provider terraform-provider-quadlet projects/quadlet-provider",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s", strings.Join(got, "\n"))
	}
}

func TestProductsFollowFromTheFiles(t *testing.T) {
	for _, test := range []struct {
		name, settings string
		files          []string
		want           []string
	}{
		{"nothing", "", []string{"README.md"}, nil},
		{"a Bake file", "", []string{"docker-bake.hcl"}, []string{"images v1.0.0: bake app docker-bake.hcl"}},
		{"a Bake file below the root", "", []string{"a/docker-bake.hcl"}, nil},
		{"a macOS app", "[macos-app]\nname = \"Hyper\"", nil, []string{"app v1.0.0: app Hyper "}},
		{"one Worker", "", []string{"cloudflare.config.ts", "docker-bake.hcl"}, []string{"workers v1.0.0: worker app ."}},
		{"one image of the repository", "[[go]]\nimages = [\"./cmd/server\"]", nil, []string{"go v1.0.0: image app ./cmd/server"}},
		{"Workers, an image and data", `
[image]
name = "media"
bake-file = "workers/media/docker-bake.hcl"
[[data]]
name = "index"
directory = "pipelines/index"`, []string{"workers/a/cloudflare.config.ts", "workers/b/cloudflare.config.ts"}, []string{
			"workers v1.0.0: worker a workers/a, worker b workers/b, image media workers/media/docker-bake.hcl",
			"data v1.0.0: data index pipelines/index"}},
	} {
		var got []string
		for _, p := range read(t, "sphr2k/App", test.settings, test.files...) {
			got = append(got, string(p.Kind)+" "+p.Tag("v1.0.0")+": "+strings.ReplaceAll(strings.Join(targets(p), ", "), "App", "app"))
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("%s: got %q", test.name, got)
		}
	}
}

func TestShips(t *testing.T) {
	module := read(t, "sphr2k/platform", "[[go]]\nproduct = \"forge\"\ndirectory = \"projects/forge\"\nimages = [\"./cmd/forge\"]\nnot-shipped = [\"config\"]")[0]
	root := read(t, "sphr2k/neonops", "[[go]]\nimages = [\"./cmd/neonops\"]")[0]
	workers := read(t, "sphr2k/mcp", "shipped = [\"workers\"]\nnot-shipped = [\"workers/old\"]", "workers/a/cloudflare.config.ts")[0]
	data := read(t, "sphr2k/mcp", "[[data]]\nname = \"index\"\ndirectory = \"pipelines/index\"\nnot-shipped = [\"tests\"]")[0]
	only := read(t, "sphr2k/app", "[[data]]\nname = \"index\"\ndirectory = \".\"\non-push = true")[0]
	for _, test := range []struct {
		product Product
		file    string
		want    bool
	}{
		{data, "pipelines/index/build.py", true},
		{data, "pipelines/index/mise.toml", true},
		{data, "pipelines/index/tests/test_build.py", false},
		{data, "pipelines/index/README.md", false},
		{data, "pipelines/index-other/build.py", false},
		{data, "product.toml", false},
		{only, "upstream", true},
		{only, "overlay/etc/AGENTS.md", true},
		{only, "AGENTS.md", false},
		{only, "product.toml", false},
		{only, "renovate.json", false},
		{only, ".github/workflows/ci.yml", false},
		{module, "projects/forge/go.mod", true},
		{module, "projects/forge/cmd/forge/main.go", true},
		{module, "projects/forge/cmd/forge/main_test.go", false},
		{module, "projects/forge/config/a.yaml", false},
		{module, "projects/forge/mise.toml", false},
		{module, "projects/forge/a/README.md", false},
		{module, "projects/forge-other/main.go", false},
		{module, "mise.toml", false},
		{root, "cmd/neonops/main.go", true},
		{root, "config/a.yaml", true},
		{root, "docs/a.txt", false},
		{root, ".github/workflows/ci.yml", false},
		{workers, "workers/a/src/index.ts", true},
		{workers, "workers/a/src/index.test.ts", false},
		{workers, "workers/a/skills/routing/SKILL.md", true},
		{workers, "workers/a/README.md", false},
		{workers, "workers/AGENTS.md", false},
		{workers, "workers/old/index.ts", false},
		{workers, "pipelines/a.py", false},
	} {
		if got := test.product.Ships(test.file); got != test.want {
			t.Errorf("%s ships %s = %t", test.product.Directory, test.file, got)
		}
	}
}

func TestRejectsWhatItCannotRelease(t *testing.T) {
	const worker = "cloudflare.config.ts"
	for _, test := range []struct{ settings, file, want string }{
		{"ship = []", "", "unknown settings"},
		{"[image]\nnam = \"a\"", worker, "unknown settings"},
		{"[[go]]\nimage = \"a\"", "", "unknown settings"},
		{"[[go]]", "", "name a provider"},
		{"[[go]]\nimages = [\"./a\", \"./b\"]", "", "need a product name"},
		{"[[go]]\nimages = [\"./../a\"]", "", "invalid Go package"},
		{"[[go]]\nimages = [\"cmd/a\"]", "", "invalid Go package"},
		{"[[go]]\nimages = [\"./a\"]\ndirectory = \"../b\"", "", "invalid module directory"},
		{"[[go]]\nimages = [\"./a\"]\nnot-shipped = [\"../b\"]", "", "invalid not-shipped path"},
		{"[[go]]\nproduct = \"p\"\nimages = [\"./a/x\", \"./b/x\"]", "", "several artifacts"},
		{"[[go]]\nproduct = \"P/x\"\nimages = [\"./a\"]", "", "invalid product name"},
		{"[[go]]\nprovider = \"a/b\"", "", "provider alone"},
		{"[[go]]\nprovider = \"a\"\ncli = \"./a\"", "", "provider alone"},
		{"[[go]]\nproduct = \"p\"\ncli = \"./a\"\n[[go]]\nproduct = \"p\"\ncli = \"./b\"", "", "several products"},
		{"[[go]]\ncli = \"./a\"", worker, "either Workers or Go"},
		{"[macos-app]\nname = \"a/b\"", "", "invalid app name"},
		{"[macos-app]\nname = \"a\"", worker, "neither Workers nor Go"},
		{"[[data]]\nname = \"a\"", "", "data needs a name and a directory"},
		{"[[data]]\nname = \"a\"\ndirectory = \"a\"\nnot-shipped = [\"../b\"]", "", "invalid not-shipped path"},
		{"shipped = [\"/etc\"]", "", "invalid path"},
		{"initial-version = \"1.0\"", "docker-bake.hcl", "initial version"},
		{"[[go]]\nimages = [\"./a\"]\ninitial-version = \"2.0\"", "", "initial version"},
	} {
		if _, err := Read("sphr2k/app", test.settings, []string{test.file}); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%q: %v, want %q", test.settings, err, test.want)
		}
	}
}
