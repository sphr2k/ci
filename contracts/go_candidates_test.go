package contracts

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// goProduct is one entry of the matrix in product.yml, together with the images go.yml builds for it.
type goProduct struct {
	name   string
	inputs map[string]string
	images []map[string]string
	raw    string
}

// goProducts selects the products of a push with the scripts that product.yml and go.yml call.
func goProducts(t *testing.T, repository, settings string) []goProduct {
	t.Helper()
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "product.toml"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("git", "-C", source, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", output, err)
	}
	selected, err := script(t, source, map[string]string{"GITHUB_EVENT_NAME": "push"}, "product.py")
	if err != nil {
		t.Fatal(err)
	}
	var result []goProduct
	for _, inputs := range decode[[]map[string]string](t, selected["go"]) {
		targets, err := script(t, source, map[string]string{
			"GITHUB_REPOSITORY": repository, "GITHUB_WORKFLOW_REF": repository + "/.github/workflows/ci.yml@refs/heads/main",
			"DIRECTORY": inputs["directory"], "PRODUCT": inputs["product"], "CLI": inputs["cli"], "IMAGES": inputs["images"],
			"PROVIDER": inputs["provider"], "NOT_SHIPPED": inputs["not-shipped"]}, "go_targets.py", "settings")
		if err != nil {
			t.Fatal(err)
		}
		result = append(result, goProduct{name: inputs["product"], inputs: inputs, raw: targets["images"],
			images: decode[[]map[string]string](t, targets["images"])})
	}
	return result
}

// candidateRun passes image digests from go-oci.yml to go.yml as the two files declare it.
type candidateRun struct {
	call, upload, download map[string]string
	stored                 artifacts
}

func newCandidateRun(t *testing.T) candidateRun {
	t.Helper()
	caller := load(t, "go.yml")
	upload, err := load(t, "go-oci.yml").Action("build", uploadAction)
	if err != nil {
		t.Fatal(err)
	}
	download, err := caller.Action("digests", downloadAction)
	if err != nil {
		t.Fatal(err)
	}
	return candidateRun{call: caller.Jobs["images"].With, upload: upload, download: download, stored: artifacts{}}
}

func callerContext(product goProduct, attempt int) map[string]string {
	context := map[string]string{"github.run_attempt": fmt.Sprint(attempt)}
	for name, value := range product.inputs {
		context["inputs."+name] = value
	}
	return context
}

func digest(product, image string, attempt int) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(fmt.Appendf(nil, "%s/%s/%d", product, image, attempt)))
}

// build stores what the build job of go-oci.yml leaves for one image.
func (r candidateRun) build(t *testing.T, product goProduct, image map[string]string, attempt int) {
	t.Helper()
	matrix := callerContext(product, attempt)
	for key, value := range image {
		matrix["matrix.image."+key] = value
	}
	// An input the caller does not pass has its default, an empty string.
	context := map[string]string{"github.run_attempt": fmt.Sprint(attempt), "runner.temp": ""}
	for _, name := range []string{"image-name", "product"} {
		context["inputs."+name] = evaluate(t, r.call[name], matrix)
	}
	record, err := json.Marshal(map[string]string{"name": image["name"], "image": "ghcr.io/example/" + image["name"],
		"digest": digest(product.name, image["name"], attempt)})
	if err != nil {
		t.Fatal(err)
	}
	name := evaluate(t, r.upload["name"], context)
	if err := r.stored.upload(name, path.Base(evaluate(t, r.upload["path"], context)), record, r.upload["overwrite"] == "true"); err != nil {
		t.Fatal(err)
	}
}

// collect returns the image digests that go.yml passes to the release of a product.
func (r candidateRun) collect(t *testing.T, product goProduct, attempt int) (map[string]string, error) {
	t.Helper()
	pattern := evaluate(t, r.download["pattern"], callerContext(product, attempt))
	directory, names := r.stored.download(t, pattern)
	slices.Sort(names)
	outputs, err := script(t, directory, map[string]string{"IMAGES": product.raw}, "go_targets.py", "collect", directory)
	if err != nil {
		return nil, fmt.Errorf("producer go-oci.yml jobs.build uploads name %q, consumer go.yml jobs.digests downloads pattern %q "+
			"for product %q attempt %d and receives %q: %w", r.upload["name"], r.download["pattern"], product.name, attempt, names, err)
	}
	result := decode[map[string]string](t, outputs["images"])
	if outputs["runtime-digest"] != "" {
		result[""] = outputs["runtime-digest"]
	}
	return result, nil
}

func expected(product goProduct, attempt int) map[string]string {
	result := map[string]string{}
	for _, image := range product.images {
		result[image["name"]] = digest(product.name, image["name"], attempt)
	}
	return result
}

func (r candidateRun) requireCollected(t *testing.T, product goProduct, attempt int) {
	t.Helper()
	if got, err := r.collect(t, product, attempt); err != nil {
		t.Error(err)
	} else if want := expected(product, attempt); !maps.Equal(got, want) {
		t.Errorf("product %q attempt %d received digests %v, want %v", product.name, attempt, got, want)
	}
}

type imageBuild struct {
	product goProduct
	image   map[string]string
}

func permutations[T any](values []T) [][]T {
	if len(values) < 2 {
		return [][]T{slices.Clone(values)}
	}
	var result [][]T
	for i, value := range values {
		rest := slices.Delete(slices.Clone(values), i, i+1)
		for _, tail := range permutations(rest) {
			result = append(result, append([]T{value}, tail...))
		}
	}
	return result
}

func platformProducts(t *testing.T) (forge, platform goProduct) {
	t.Helper()
	settings, err := os.ReadFile("testdata/platform-6eb8b09/product.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, product := range goProducts(t, "sphr2k/platform", string(settings)) {
		switch product.name {
		case "forge":
			forge = product
		case "platform":
			platform = product
		}
	}
	names := func(product goProduct) (result []string) {
		for _, image := range product.images {
			result = append(result, image["name"])
		}
		return result
	}
	if got := names(forge); !slices.Equal(got, []string{"forge"}) {
		t.Fatalf("forge builds %q", got)
	}
	if got := names(platform); !slices.Equal(got, []string{"platform-operator", "platform-agent"}) {
		t.Fatalf("platform builds %q", got)
	}
	return forge, platform
}

func builds(products ...goProduct) (result []imageBuild) {
	for _, product := range products {
		for _, image := range product.images {
			result = append(result, imageBuild{product, image})
		}
	}
	return result
}

// Two products of one run finish in any order, in a first attempt and after "Re-run all jobs". Each release receives the
// images of its own product and attempt.
func TestGoReleasesReceiveTheirOwnImages(t *testing.T) {
	forge, platform := platformProducts(t)
	for _, order := range permutations(builds(forge, platform)) {
		var label []string
		for _, build := range order {
			label = append(label, build.image["name"])
		}
		t.Run(strings.Join(label, ","), func(t *testing.T) {
			t.Parallel()
			run := newCandidateRun(t)
			for attempt := 1; attempt <= 2; attempt++ {
				left := map[string]int{forge.name: len(forge.images), platform.name: len(platform.images)}
				for _, build := range order {
					run.build(t, build.product, build.image, attempt)
					if left[build.product.name]--; left[build.product.name] == 0 {
						// The collector may start at once, or after the other product has finished.
						run.requireCollected(t, build.product, attempt)
					}
				}
				run.requireCollected(t, forge, attempt)
				run.requireCollected(t, platform, attempt)
			}
		})
	}
}

// Evidence belongs to one attempt, so "Re-run failed jobs" cannot complete a release. It must fail rather than combine
// images of two attempts.
func TestGoReleaseRejectsImagesOfAnEarlierAttempt(t *testing.T) {
	_, platform := platformProducts(t)
	run := newCandidateRun(t)
	for _, image := range platform.images {
		run.build(t, platform, image, 1)
	}
	run.build(t, platform, platform.images[1], 2)
	if got, err := run.collect(t, platform, 2); err == nil {
		t.Errorf("attempt 2 rebuilt only %q and still received %v", platform.images[1]["name"], got)
	}
}

func TestGoReleaseRejectsAnIncompleteOrForeignImageSet(t *testing.T) {
	_, platform := platformProducts(t)
	run := newCandidateRun(t)
	run.build(t, platform, platform.images[0], 1)
	if got, err := run.collect(t, platform, 1); err == nil {
		t.Errorf("one of two images is missing, received %v", got)
	}
	run.build(t, platform, platform.images[1], 1)
	run.requireCollected(t, platform, 1)
	run.build(t, platform, map[string]string{"name": "unexpected", "target": "./cmd/unexpected"}, 1)
	if got, err := run.collect(t, platform, 1); err == nil {
		t.Errorf("an undeclared image was accepted: %v", got)
	}
}

// One product may be named like the start of another one or of an image.
func TestGoReleasesWithSimilarNamesStaySeparate(t *testing.T) {
	products := goProducts(t, "sphr2k/example", `
[[go]]
product = "app"
directory = "app"
images = ["./cmd/server", "./cmd/1-server"]

[[go]]
product = "app-1"
directory = "app-1"
images = ["./cmd/server"]
[[go]]
product = "1-app"
directory = "1-app"
images = ["./cmd/app"]
`)
	run := newCandidateRun(t)
	for _, build := range builds(products...) {
		run.build(t, build.product, build.image, 1)
	}
	for _, product := range products {
		run.requireCollected(t, product, 1)
	}
}

func TestGoReleaseOfTheRepositoryImage(t *testing.T) {
	products := goProducts(t, "sphr2k/example", "[[go]]\nimages = [\"./cmd/example\"]\n")
	run := newCandidateRun(t)
	run.build(t, products[0], products[0].images[0], 1)
	run.requireCollected(t, products[0], 1)
}
