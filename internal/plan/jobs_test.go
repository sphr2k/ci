package plan

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/product"
)

func target(name, kind, path string) product.Target {
	return product.Target{Name: name, Kind: kind, Path: path}
}

func TestJobs(t *testing.T) {
	build := Decision{Action: Build, Version: "v1.2.0", Tag: "app/v1.2.0"}
	app := Product{Name: "app", Kind: product.Go, Directory: "projects/app", Check: true, Release: build,
		Build: []product.Target{target("appctl", "cli", "./cmd/appctl"), target("server", "image", "./cmd/server"), target("agent", "image", "./cmd/agent")}}
	only := Product{Kind: product.Go, Directory: ".", Check: true, Release: build, Build: []product.Target{target("tool", "image", "./cmd/tool")}}
	provider := Product{Name: "box", Kind: product.Go, Directory: "provider", Check: true, Release: Decision{Action: None},
		Build: []product.Target{target("terraform-provider-box", "provider", "provider")}}
	builder := Product{Name: "box", Kind: product.Go, Directory: "provider", Check: true, CheckProvider: true, Release: Decision{Action: None}}
	tests := Product{Name: "tests", Kind: product.Go, Directory: "tests", Check: true, Release: Decision{Action: None}}
	recovered := Product{Name: "old", Kind: product.Go, Directory: "old", Release: Decision{Action: Recover, Version: "v1.0.0", ReleaseID: 7}}
	workers := Product{Kind: product.Workers, Directory: ".", Check: true, Release: build, Build: []product.Target{target("api", "worker", "api"), target("helper", "image", "docker-bake.hcl")}}
	images := Product{Kind: product.Images, Directory: ".", Check: true, Release: build, Build: []product.Target{target("app", "bake", "docker-bake.hcl")}}
	app4mac := Product{Kind: product.App, Directory: ".", Check: true, Release: build, Build: []product.Target{target("App", "app", "")}}
	data := Product{Name: "index", Kind: product.Data, Directory: "index", Check: true, Release: Decision{Action: Build, Channel: "index-main"}, Build: []product.Target{target("index", "data", "index")}}
	none := []Artifact{}
	for name, test := range map[string]struct {
		product Product
		want    Job
	}{
		"Go product": {app, Job{Name: "app", Directory: "projects/app", Check: true, Release: true, Version: "v1.2.0", CLI: []Artifact{{"cli", "appctl", "./cmd/appctl"}},
			Images: []Artifact{{"server", "server", "./cmd/server"}, {"agent", "agent", "./cmd/agent"}}, Providers: none}},
		"only image of a repository": {only, Job{Name: "go", Directory: ".", Check: true, Release: true, Version: "v1.2.0", CLI: none, Images: []Artifact{{"runtime", "tool", "./cmd/tool"}}, Providers: none}},
		"provider on a pull request": {provider, Job{Name: "box", Directory: "provider", Check: true, CLI: none, Images: none, Providers: []Artifact{{"terraform-provider-box", "box", "provider"}}}},
		"only the builder changed":   {builder, Job{Name: "box", Directory: "provider", Check: true, CheckProvider: true, CLI: none, Images: none, Providers: none}},
		"only tests changed":         {tests, Job{Name: "tests", Directory: "tests", Check: true, CLI: none, Images: none, Providers: none}},
		// It must not build anything: the version keeps its original artifacts.
		"interrupted release": {recovered, Job{Name: "old", Directory: "old", Release: true, CLI: none, Images: none, Providers: none}},
		"Workers":             {workers, Job{Name: "workers", Directory: ".", Check: true, Release: true, Version: "v1.2.0", CLI: none, Images: none, Providers: none, Packages: true, Container: true}},
		"Bake file":           {images, Job{Name: "images", Directory: ".", Check: true, Release: true, Version: "v1.2.0", CLI: none, Images: none, Providers: none, Bake: true}},
		"macOS app":           {app4mac, Job{Name: "app", Directory: ".", Check: true, Release: true, Version: "v1.2.0", CLI: none, Images: none, Providers: none}},
		"data":                {data, Job{Name: "index", Directory: "index", Check: true, Release: true, CLI: none, Images: none, Providers: none, Packages: true}},
	} {
		whole := Plan{Repository: "sphr2k/app", Event: "push", Source: "c", Products: []Product{
			{Name: "idle", Kind: product.Go, Release: Decision{Action: None}}, test.product, {Name: "broken", Kind: product.Go, Check: true, Release: Decision{Action: None}, Error: "conflict"}}}
		jobs, err := whole.Jobs()
		if err != nil {
			t.Fatal(name, err)
		}
		test.want.Plan = Plan{Repository: "sphr2k/app", Event: "push", Source: "c", Products: []Product{test.product}}
		if got := jobs[test.product.Kind]; !reflect.DeepEqual(got, []Job{test.want}) {
			t.Errorf("%s: got %+v", name, got)
		}
		for kind, others := range jobs {
			if kind != test.product.Kind && len(others) != 0 {
				t.Errorf("%s: also runs %s", name, kind)
			}
		}
		if len(whole.Products) != 3 {
			t.Errorf("%s: the plan itself has changed", name)
		}
	}
	unknown := Plan{Products: []Product{{Kind: product.Go, Check: true, Build: []product.Target{target("x", "other", "")}}}}
	if err := unknown.Outputs(&strings.Builder{}); err == nil {
		t.Error("nobody builds the artifact")
	}
}

func TestOutputsAreOneLineEach(t *testing.T) {
	p := Plan{Check: true, Products: []Product{{Name: "app", Kind: product.Go, Check: true, Release: Decision{Action: Build, Version: "v1.0.0", Notes: "- feat: a\n- fix: b\ncheck=false\n"}}}}
	var out strings.Builder
	if err := p.Outputs(&out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 7 || lines[1] != "workers=[]" || lines[2] != "images=[]" || lines[3] != "app=[]" || lines[4] != "data=[]" || lines[5] != "check=true" || lines[6] != "announce=true" {
		t.Fatalf("got %q", lines)
	}
	var jobs []Job
	if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[0], "go=")), &jobs); err != nil || len(jobs) != 1 || !reflect.DeepEqual(jobs[0].Plan.Products, p.Products) {
		t.Errorf("got %+v, %v", jobs, err)
	}
}

// It has nothing to do in a run that releases nothing, so the products count, not the jobs.
func TestDeploymentsWaitForProducts(t *testing.T) {
	for want, products := range map[string][]Product{
		"true":  {{Kind: product.Data, Release: Decision{Action: None}}},
		"false": {{Kind: product.App, Release: Decision{Action: None}}},
	} {
		var out strings.Builder
		if err := (Plan{Products: products}).Outputs(&out); err != nil || !strings.HasSuffix(out.String(), "announce="+want+"\n") {
			t.Errorf("got %q, %v", out.String(), err)
		}
	}
	var out strings.Builder
	if err := (Plan{Check: true}).Outputs(&out); err != nil || !strings.HasSuffix(out.String(), "announce=false\n") {
		t.Errorf("without a product: got %q, %v", out.String(), err)
	}
}
