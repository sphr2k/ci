package plan

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/sphr2k/ci/internal/product"
)

// Job is what a workflow runs for one product. The workflow only reads these values, it decides nothing itself.
type Job struct {
	Name      string `json:"name"`
	Directory string `json:"directory"`
	Check     bool   `json:"check"`
	// CheckProvider also runs the check of a provider that is not built.
	CheckProvider bool `json:"checkProvider"`
	// Release says that the run publishes a version or a channel, or completes an earlier version.
	Release bool `json:"release"`
	// Version is what the artifacts are built as. A pull request and a completed release have none.
	Version string `json:"version"`
	// Artifacts to build, by the workflow that builds them.
	CLI       []Artifact `json:"cli"`
	Images    []Artifact `json:"images"`
	Providers []Artifact `json:"providers"`
	// Packages are Workers or data, built together.
	Packages bool `json:"packages"`
	// Container is the image that belongs to the Workers.
	Container bool `json:"container"`
	// Bake builds the images of a Bake file.
	Bake bool `json:"bake"`
	// Plan is the plan of this product alone, for the commands of cictl.
	Plan Plan `json:"plan"`
}

// Artifact is one artifact of a Go product.
type Artifact struct {
	// Artifact is its name in the release.
	Artifact string `json:"artifact"`
	// Name of the binary, or of the provider without its prefix.
	Name string `json:"name"`
	// Path is the Go package or the module.
	Path string `json:"path"`
}

// Artifact is the name of a target in the release. The CLI and the only image of a repository have fixed names.
func (p Product) Artifact(target product.Target) string {
	switch {
	case target.Kind == "cli":
		return "cli"
	case target.Kind == "image" && p.Kind == product.Go && p.Name == "":
		return "runtime"
	}
	return target.Name
}

// Jobs returns the products with something to do, by their kind. A product that could not be planned has no job.
func (p Plan) Jobs() (map[product.Kind][]Job, error) {
	result := map[product.Kind][]Job{product.Go: {}, product.Workers: {}, product.Images: {}, product.App: {}, product.Data: {}}
	for _, item := range p.Products {
		if item.Error != "" || !item.Check && len(item.Build) == 0 && item.Release.Action == None {
			continue
		}
		job := Job{Name: label(item), Directory: item.Directory, Check: item.Check, CheckProvider: item.CheckProvider, Release: item.Release.Action != None,
			CLI: []Artifact{}, Images: []Artifact{}, Providers: []Artifact{}, Plan: p}
		job.Plan.Products = []Product{item}
		if item.Release.Action == Build {
			job.Version = item.Release.Version
		}
		for _, target := range item.Build {
			artifact := Artifact{item.Artifact(target), target.Name, target.Path}
			switch {
			case target.Kind == "cli":
				job.CLI = append(job.CLI, artifact)
			case target.Kind == "provider":
				artifact.Name = strings.TrimPrefix(target.Name, product.Provider)
				job.Providers = append(job.Providers, artifact)
			case target.Kind == "image" && item.Kind == product.Go:
				job.Images = append(job.Images, artifact)
			case target.Kind == "image":
				job.Container = true
			case target.Kind == "worker" || target.Kind == "data":
				job.Packages = true
			case target.Kind == "bake":
				job.Bake = true
			case target.Kind == "app":
				// app.yml always builds the only app of a repository.
			default:
				return nil, fmt.Errorf("%s: unknown kind of artifact %q", target.Name, target.Kind)
			}
		}
		result[item.Kind] = append(result[item.Kind], job)
	}
	return result, nil
}

// Outputs writes the jobs as outputs of a GitHub step: a list for each kind of product, whether the checks of the
// repository run, and whether the update run starts afterwards.
func (p Plan) Outputs(out io.Writer) error {
	jobs, err := p.Jobs()
	if err != nil {
		return err
	}
	for _, kind := range []product.Kind{product.Go, product.Workers, product.Images, product.App, product.Data} {
		line, err := json.Marshal(jobs[kind])
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, "%s=%s\n", kind, line); err != nil {
			return err
		}
	}
	// The update run serves deployments. They wait for products, but not for a macOS app.
	announce := slices.ContainsFunc(p.Products, func(item Product) bool { return item.Kind != product.App })
	_, err = fmt.Fprintf(out, "check=%t\nannounce=%t\n", p.Check, announce)
	return err
}
