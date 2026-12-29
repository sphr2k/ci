package contracts

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/sphr2k/ci/internal/gittest"
	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/release"
	"github.com/sphr2k/ci/internal/source"
)

// goJobs plans the first release of every Go product, as product.yml passes them to go.yml.
func goJobs(t *testing.T, repository, settings string) []plan.Job {
	t.Helper()
	repo := gittest.New(t)
	head := repo.Commit("feat: start", gittest.Files("product.toml", settings))
	opened, err := source.Open(repo.Directory)
	if err != nil {
		t.Fatal(err)
	}
	planned, err := plan.Evaluate(plan.Event{Name: "push", Repository: repository, Ref: "refs/heads/main", SHA: head, Protected: true},
		&plan.Inventory{Main: plan.Branch{SHA: head, Protected: true}}, opened)
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := planned.Jobs()
	if err != nil {
		t.Fatal(err)
	}
	return jobs[product.Go]
}

// candidateRun passes images from go-oci.yml to release-finalize.yml as the files declare it.
type candidateRun struct {
	call, upload, release, download map[string]string
	stored                          artifacts
}

func newCandidateRun(t *testing.T) candidateRun {
	t.Helper()
	caller := load(t, "go.yml")
	upload, err := load(t, "go-oci.yml").Action("publish", uploadAction)
	if err != nil {
		t.Fatal(err)
	}
	download, err := load(t, "release-finalize.yml").Action("publish", downloadAction)
	if err != nil {
		t.Fatal(err)
	}
	return candidateRun{call: caller.Jobs["image-publish"].With, upload: upload, release: caller.Jobs["release"].With, download: download, stored: artifacts{}}
}

func digest(product, image string, attempt int) string {
	return fmt.Sprintf("ghcr.io/example/%s@sha256:%x", image, sha256.Sum256(fmt.Appendf(nil, "%s/%s/%d", product, image, attempt)))
}

// build stores what the publish job of go-oci.yml leaves for one image.
func (r candidateRun) build(t *testing.T, job plan.Job, image plan.Artifact, attempt int) {
	t.Helper()
	matrix := map[string]string{"fromJSON(inputs.job).name": job.Name, "matrix.image.artifact": image.Artifact, "matrix.image.name": image.Name}
	context := map[string]string{"github.run_attempt": fmt.Sprint(attempt)}
	for _, name := range []string{"name", "product"} {
		context["inputs."+name] = evaluate(t, r.call[name], matrix)
	}
	built, err := json.Marshal(map[string]string{context["inputs.name"]: digest(job.Name, image.Artifact, attempt)})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.stored.upload(evaluate(t, r.upload["name"], context), evaluate(t, r.upload["path"], context), built, r.upload["overwrite"] == "true"); err != nil {
		t.Fatal(err)
	}
}

// collect returns the images that a release accepts.
func (r candidateRun) collect(t *testing.T, job plan.Job, attempt int) (map[string]string, error) {
	t.Helper()
	if r.release["job"] != "${{ inputs.job }}" {
		t.Fatalf("go.yml releases %q", r.release["job"])
	}
	pattern := evaluate(t, r.download["pattern"], map[string]string{"github.run_attempt": fmt.Sprint(attempt), "fromJSON(inputs.job).name": job.Name})
	directory, names := r.stored.download(t, pattern)
	slices.Sort(names)
	built, err := release.Collect(directory)
	if err != nil {
		t.Fatal(err)
	}
	components, err := release.Match(job.Plan.Products[0], built)
	if err != nil {
		return nil, fmt.Errorf("producer go-oci.yml jobs.publish uploads name %q, consumer release-finalize.yml downloads pattern %q "+
			"for product %q attempt %d and receives %q: %w", r.upload["name"], r.download["pattern"], job.Name, attempt, names, err)
	}
	result := map[string]string{}
	for name, component := range components {
		result[name] = component.Image
	}
	return result, nil
}

func (r candidateRun) requireCollected(t *testing.T, job plan.Job, attempt int) {
	t.Helper()
	want := map[string]string{}
	for _, image := range job.Images {
		want[image.Artifact] = digest(job.Name, image.Artifact, attempt)
	}
	if got, err := r.collect(t, job, attempt); err != nil {
		t.Error(err)
	} else if !maps.Equal(got, want) {
		t.Errorf("product %q attempt %d received %v, want %v", job.Name, attempt, got, want)
	}
}

type imageBuild struct {
	job   plan.Job
	image plan.Artifact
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

// platformProducts leaves out the CLI: this is about the matrix of images.
func platformProducts(t *testing.T) (forge, platform plan.Job) {
	t.Helper()
	settings, err := os.ReadFile("testdata/platform-6eb8b09/product.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range goJobs(t, "sphr2k/platform", string(settings)) {
		item := &job.Plan.Products[0]
		item.Build = slices.DeleteFunc(slices.Clone(item.Build), func(target product.Target) bool { return target.Kind == "cli" })
		switch job.Name {
		case "forge":
			forge = job
		case "platform":
			platform = job
		}
	}
	names := func(job plan.Job) (result []string) {
		for _, image := range job.Images {
			result = append(result, image.Artifact)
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

func builds(jobs ...plan.Job) (result []imageBuild) {
	for _, job := range jobs {
		for _, image := range job.Images {
			result = append(result, imageBuild{job, image})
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
			label = append(label, build.image.Artifact)
		}
		t.Run(strings.Join(label, ","), func(t *testing.T) {
			t.Parallel()
			run := newCandidateRun(t)
			for attempt := 1; attempt <= 2; attempt++ {
				left := map[string]int{forge.Name: len(forge.Images), platform.Name: len(platform.Images)}
				for _, build := range order {
					run.build(t, build.job, build.image, attempt)
					if left[build.job.Name]--; left[build.job.Name] == 0 {
						// The release may start at once, or after the other product has finished.
						run.requireCollected(t, build.job, attempt)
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
	for _, image := range platform.Images {
		run.build(t, platform, image, 1)
	}
	run.build(t, platform, platform.Images[1], 2)
	if got, err := run.collect(t, platform, 2); err == nil {
		t.Errorf("attempt 2 rebuilt only %q and still received %v", platform.Images[1].Name, got)
	}
}

func TestGoReleaseRejectsAnIncompleteOrForeignImageSet(t *testing.T) {
	_, platform := platformProducts(t)
	run := newCandidateRun(t)
	run.build(t, platform, platform.Images[0], 1)
	if got, err := run.collect(t, platform, 1); err == nil {
		t.Errorf("one of two images is missing, received %v", got)
	}
	run.build(t, platform, platform.Images[1], 1)
	run.requireCollected(t, platform, 1)
	run.build(t, platform, plan.Artifact{Artifact: "unexpected", Name: "unexpected"}, 1)
	if got, err := run.collect(t, platform, 1); err == nil {
		t.Errorf("an undeclared image was accepted: %v", got)
	}
}

// One product may be named like the start of another one or of an image.
func TestGoReleasesWithSimilarNamesStaySeparate(t *testing.T) {
	jobs := goJobs(t, "sphr2k/example", `
[[go]]
product = "app"
directory = "app"
images = ["./cmd/server", "./cmd/1-server"]

[[go]]
product = "app-1"
directory = "app-1"
images = ["./cmd/server-1", "./cmd/x"]
[[go]]
product = "1-app"
directory = "1-app"
images = ["./cmd/app"]
`)
	if len(jobs) != 3 {
		t.Fatalf("got %d products", len(jobs))
	}
	run := newCandidateRun(t)
	for _, build := range builds(jobs...) {
		run.build(t, build.job, build.image, 1)
	}
	for _, job := range jobs {
		run.requireCollected(t, job, 1)
	}
}

func TestGoReleaseOfTheRepositoryImage(t *testing.T) {
	jobs := goJobs(t, "sphr2k/example", "[[go]]\nimages = [\"./cmd/example\"]\n")
	run := newCandidateRun(t)
	run.build(t, jobs[0], jobs[0].Images[0], 1)
	run.requireCollected(t, jobs[0], 1)
}
