// Package plan decides what a run checks, builds and releases. The same commit, event and inventory always give the same
// plan. A plan authorizes nothing: the release checks the state of main and of its version again.
package plan

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/source"
)

// Plan is the decision for one repository.
type Plan struct {
	Repository string `json:"repository"`
	Event      string `json:"event"`
	Source     string `json:"source"`
	// Base is the commit a pull request is compared with.
	Base string `json:"base,omitempty"`
	// Check runs the repository's own checks, because no product does.
	Check    bool      `json:"check"`
	Reason   string    `json:"reason,omitempty"`
	Products []Product `json:"products"`
}

// Product is the decision for one product.
type Product struct {
	Name      string       `json:"name"`
	Kind      product.Kind `json:"kind"`
	Directory string       `json:"directory"`
	// Check runs the checks of the product.
	Check bool `json:"check"`
	// CheckProvider runs the check of a provider that is not built. Building one includes it.
	CheckProvider bool `json:"checkProvider,omitempty"`
	// Build lists the artifacts to build.
	Build   []product.Target `json:"build"`
	Reason  string           `json:"reason"`
	Release Decision         `json:"release"`
	// Error stops this product only. The run fails nevertheless.
	Error string `json:"error,omitempty"`
}

// Action is what a run does with a version.
type Action string

const (
	// None releases nothing.
	None Action = "none"
	// Build releases new artifacts.
	Build Action = "build"
	// Recover completes a reserved version with its original artifacts.
	Recover Action = "recover"
)

// Decision is what a run releases.
type Decision struct {
	Action   Action `json:"action"`
	Version  string `json:"version,omitempty"`
	Tag      string `json:"tag,omitempty"`
	Previous string `json:"previousVersion,omitempty"`
	Breaking bool   `json:"breaking,omitempty"`
	Notes    string `json:"notes,omitempty"`
	// ReleaseID is the reservation to complete.
	ReleaseID int64 `json:"releaseId,omitempty"`
	// Channel is the tag that follows the newest build of data without a version.
	Channel string `json:"channel,omitempty"`
	Reason  string `json:"reason"`
}

// Evaluate plans a run. Only a run on main needs an inventory.
func Evaluate(event Event, inventory *Inventory, repo *source.Repository) (Plan, error) {
	result := Plan{Repository: event.Repository, Event: event.Name, Source: event.SHA, Products: []Product{}}
	if err := event.validate(); err != nil {
		return result, err
	}
	products, err := Products(event.Repository, event.SHA, repo)
	if err != nil {
		return result, err
	}
	// Data at the root has the same tasks as the repository.
	if !slices.ContainsFunc(products, func(p product.Product) bool { return p.Kind != product.Data || p.Directory == "." }) {
		result.Check, result.Reason = true, "no product runs the checks of the repository"
	}
	if event.Name == "pull_request" {
		return pullRequest(result, products, repo)
	}
	return result, release(&result, event, inventory, products, repo)
}

// Products reads what a commit of a repository releases.
func Products(repository, revision string, repo *source.Repository) ([]product.Product, error) {
	settings, _, err := repo.Read(revision, product.Settings)
	if err != nil {
		return nil, err
	}
	files, err := repo.Files(revision)
	if err != nil {
		return nil, err
	}
	return product.Read(repository, settings, files)
}

// pullRequest plans the products that a pull request concerns. It releases nothing and needs no inventory.
func pullRequest(result Plan, products []product.Product, repo *source.Repository) (Plan, error) {
	var changed []string
	base, comparison := repo.Parent(result.Source)
	if comparison == nil {
		result.Base = base
		changed, comparison = repo.Changed(base, result.Source)
	}
	for _, p := range products {
		scope, reason := everything, "the comparison with the base failed: "+fmt.Sprint(comparison)
		if comparison == nil {
			scope, reason = affected(p, changed)
		}
		planned := Product{Name: p.Name, Kind: p.Kind, Directory: p.Directory, Check: scope > nothing, Build: []product.Target{},
			Reason: reason, Release: Decision{Action: None, Reason: "a pull request releases nothing"}}
		planned.CheckProvider = scope == builder
		if scope == everything {
			planned.Build = pullRequestBuilds(p)
		}
		result.Products = append(result.Products, planned)
	}
	return result, nil
}

// pullRequestBuilds leaves out Go images. They contain the same module that the check compiles, and need a registry.
func pullRequestBuilds(p product.Product) []product.Target {
	return slices.DeleteFunc(slices.Clone(p.Targets), func(target product.Target) bool {
		return p.Kind == product.Go && target.Kind == "image"
	})
}

type scope int

const (
	nothing scope = iota
	checks
	// builder also applies the changes to the source of a provider and tests them. That takes minutes instead of half an hour.
	builder
	everything
)

// sharedInputs concern every product: its declaration, its workflow and the tools of its checks.
var sharedInputs = []string{product.Settings, ".github", "mise.toml", "mise.lock"}

// affected selects by module. It compares paths instead of package graphs, so it can select too much. It leaves out the build
// of a provider if only shared inputs or files that do not ship have changed. So a provider that product.toml renames is
// first built by its release on main.
func affected(p product.Product, changed []string) (scope, string) {
	found, reason := nothing, "nothing changed in "+p.Directory
	raise := func(to scope, why string) {
		if to > found {
			found, reason = to, why
		}
	}
	provider := slices.ContainsFunc(p.Targets, func(target product.Target) bool { return target.Kind == "provider" })
	for _, file := range changed {
		if !slices.ContainsFunc(sharedInputs, func(path string) bool { return product.Within(path, file) }) {
			continue
		}
		// Nothing of this goes into a provider, which takes long to build. Its Go is the one in mise.toml of sphr2k/ci.
		if !provider {
			return everything, file + " concerns every product"
		}
		raise(checks, file+" concerns the checks of every product")
	}
	if p.Kind == product.Workers || p.Kind == product.Images || p.Kind == product.App {
		return everything, "the product covers the repository"
	}
	for _, file := range changed {
		if !product.Within(p.Directory, file) {
			continue
		}
		ships := p.Ships(file)
		file := strings.TrimPrefix(file, p.Directory+"/")
		switch {
		case p.Kind != product.Go:
			return everything, file + " changed"
		case strings.HasSuffix(file, ".md") || product.Within("docs", file):
			if found == nothing {
				reason = "only documentation changed"
			}
		case strings.HasSuffix(file, "_test.go") || slices.Contains(strings.Split(file, "/"), "testdata"):
			raise(checks, "only tests changed")
		case !ships && provider:
			raise(builder, file+" is not shipped, but can break the build")
		case !ships:
			raise(checks, file+" is not shipped")
		default:
			return everything, file + " changed"
		}
	}
	return found, reason
}

// Failed names the products that could not be planned.
func (p Plan) Failed() error {
	var failed []error
	for _, product := range p.Products {
		if product.Error != "" {
			failed = append(failed, fmt.Errorf("%s: %s", label(product), product.Error))
		}
	}
	return errors.Join(failed...)
}

func label(p Product) string {
	if p.Name == "" {
		return string(p.Kind)
	}
	return p.Name
}

// Explain writes the plan for a person.
func (p Plan) Explain(out io.Writer) {
	_, _ = fmt.Fprintf(out, "%s: %s of %.12s\n", p.Repository, p.Event, p.Source)
	if p.Base != "" {
		_, _ = fmt.Fprintf(out, "compared with %.12s\n", p.Base)
	}
	if p.Reason != "" {
		_, _ = fmt.Fprintf(out, "repository checks: %t, %s\n", p.Check, p.Reason)
	}
	for _, product := range p.Products {
		_, _ = fmt.Fprintf(out, "\n%s (%s in %s)\n", label(product), product.Kind, product.Directory)
		if product.Error != "" {
			_, _ = fmt.Fprintf(out, "  error    %s\n", product.Error)
			continue
		}
		var names []string
		for _, target := range product.Build {
			names = append(names, target.Name+" ("+target.Kind+")")
		}
		if len(names) == 0 {
			names = []string{"nothing"}
		}
		_, _ = fmt.Fprintf(out, "  check    %t, %s\n  build    %s\n", product.Check, product.Reason, strings.Join(names, ", "))
		decision := product.Release
		_, _ = fmt.Fprintf(out, "  release  %s\n", strings.TrimSpace(string(decision.Action)+" "+decision.Tag+decision.Channel)+", "+decision.Reason)
	}
}
