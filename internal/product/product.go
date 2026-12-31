// Package product reads what a repository releases. A repository says in product.toml only what does not follow from
// its files:
//
//	shipped = ["workers"]            # changing these releases a version, default is everything
//	not-shipped = ["scripts"]        # except these, besides tests and documentation
//	initial-version = "v1.0.0"       # the lowest version of the images of a Bake file or of a macOS app
//
//	[image]                          # released together with the Workers
//	name = "app-image"
//	bake-file = "docker-bake.hcl"
//	smoke = ["python3", "/app/smoke.py"]
//
//	[macos-app]                      # an app for macOS arm64, released as a ZIP on GitHub
//	name = "App"
//
//	[[go]]                           # one table per Go product
//	product = "app"
//	directory = "projects/app"
//	cli = "./cmd/app"
//	images = ["./cmd/server"]
//	provider = "app"                 # an OpenTofu provider is released on its own
//	initial-version = "v2.0.0"       # the next release gets at least this version
//	not-shipped = ["test"]
//
//	[[data]]                         # rebuilt on a schedule or by hand
//	name = "app-index"
//	directory = "pipelines/index"
//	on-push = true                   # a push to main that changes the directory also releases it
//	not-shipped = ["tests"]          # except these, besides documentation
package product

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/sphr2k/ci/internal/version"
)

// Settings is the file with a repository's differences from the default.
const Settings = "product.toml"

// Kind selects how a product is built.
type Kind string

// A repository has Workers, a macOS app, the images of a Bake file or Go products. Data can accompany each of them.
const (
	Go      Kind = "go"
	Workers Kind = "workers"
	Images  Kind = "images"
	App     Kind = "app"
	Data    Kind = "data"
)

// Target is one artifact of a product.
type Target struct {
	Name string `json:"name"`
	// Kind is cli, image, provider, worker, bake, app or data.
	Kind string `json:"kind"`
	// Path is a Go package, a directory or a Bake file.
	Path string `json:"path,omitempty"`
	// Smoke is the command that shows that an image starts.
	Smoke []string `json:"smoke,omitempty"`
}

// Product is released under one version. The only product of a repository has no name.
type Product struct {
	Name      string
	Kind      Kind
	Directory string
	Targets   []Target
	// InitialVersion is the lowest version that a release may get. Empty means version.First.
	InitialVersion string
	// OnPush says that a push to main releases data when shipped files have changed. All other products do that anyway.
	OnPush  bool
	shipped paths
}

// Tag returns the Git tag of a version.
func (p Product) Tag(version string) string { return p.Prefix() + version }

// Prefix is what the tags of a named product start with.
func (p Product) Prefix() string {
	if p.Name == "" || p.Kind != Go {
		return ""
	}
	return p.Name + "/"
}

// Channel is the tag that follows the newest release of data.
func (p Product) Channel() string { return p.Name + "-main" }

// Ships reports whether changing a file releases the product.
func (p Product) Ships(file string) bool { return p.shipped.match(file) }

type paths struct {
	include, exclude []string
	excludeFile      func(name string) bool
}

func (p paths) match(file string) bool {
	in := func(directory string) bool { return Within(directory, file) }
	return slices.ContainsFunc(p.include, in) && !slices.ContainsFunc(p.exclude, in) && !p.excludeFile(path.Base(file))
}

// Within reports whether a file is the path itself or lies below it.
func Within(directory, file string) bool {
	return directory == "." || file == directory || strings.HasPrefix(file, directory+"/")
}

// These release nothing. In a Go product or data they are relative to its directory, otherwise to the repository.
var (
	notShippedGo = []string{"docs", "hack", ".github", "mise.toml", "mise.lock", ".golangci.yml", ".copier-answers.yml",
		".gitignore", Settings}
	notShipped     = []string{"docs", ".github", ".gitignore", ".copier-answers.yml", Settings}
	notShippedData = append([]string{"README.md", "AGENTS.md", "renovate.json"}, notShipped...)
)

type settings struct {
	Shipped        []string       `toml:"shipped"`
	NotShipped     []string       `toml:"not-shipped"`
	InitialVersion string         `toml:"initial-version"`
	Image          *imageSettings `toml:"image"`
	App            *appSettings   `toml:"macos-app"`
	Go             []goSettings   `toml:"go"`
	Data           []dataSettings `toml:"data"`
}

type imageSettings struct {
	Name     string   `toml:"name"`
	BakeFile string   `toml:"bake-file"`
	Smoke    []string `toml:"smoke"`
}

type appSettings struct {
	Name string `toml:"name"`
}

type goSettings struct {
	Product        string   `toml:"product"`
	Directory      string   `toml:"directory"`
	CLI            string   `toml:"cli"`
	Images         []string `toml:"images"`
	Provider       string   `toml:"provider"`
	NotShipped     []string `toml:"not-shipped"`
	InitialVersion string   `toml:"initial-version"`
}

type dataSettings struct {
	Name       string   `toml:"name"`
	Directory  string   `toml:"directory"`
	OnPush     bool     `toml:"on-push"`
	NotShipped []string `toml:"not-shipped"`
}

var (
	name      = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	binary    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	goPackage = regexp.MustCompile(`^\./[A-Za-z0-9_][A-Za-z0-9_./-]*$`)
	filePath  = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_./-]*$`)
)

const (
	workerConfig = "cloudflare.config.ts"
	bakeFile     = "docker-bake.hcl"
)

// Provider is what the names of OpenTofu providers start with.
const Provider = "terraform-provider-"

func validPath(value string) bool {
	return filePath.MatchString(value) && path.Clean(value) == value && !strings.HasPrefix(value, "..")
}

// Read returns the products of a repository. `content` is its product.toml, `files` are all of its paths. A repository
// without a product only has checks.
func Read(repository, content string, files []string) ([]Product, error) {
	var s settings
	if err := toml.NewDecoder(strings.NewReader(content)).DisallowUnknownFields().Decode(&s); err != nil {
		var strict *toml.StrictMissingError
		if errors.As(err, &strict) {
			return nil, fmt.Errorf("%s: unknown settings\n%s", Settings, strict.String())
		}
		return nil, fmt.Errorf("%s: %w", Settings, err)
	}
	products, err := s.products(repository, files)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", Settings, err)
	}
	return products, nil
}

func (s settings) products(repository string, files []string) ([]Product, error) {
	for _, value := range slices.Concat(s.Shipped, s.NotShipped) {
		if !validPath(value) {
			return nil, fmt.Errorf("invalid path %q", value)
		}
	}
	if err := validInitial(s.InitialVersion); err != nil {
		return nil, err
	}
	repositoryName := repository[strings.LastIndex(repository, "/")+1:]
	// Other Markdown can be content, such as the skills that a Worker serves.
	shipped := paths{include: s.Shipped, exclude: slices.Concat(notShipped, s.NotShipped), excludeFile: func(name string) bool {
		return name == "README.md" || name == "AGENTS.md" || strings.Contains(name, ".test.")
	}}
	if len(shipped.include) == 0 {
		shipped.include = []string{"."}
	}
	var workers []Target
	for _, file := range files {
		if directory, base := path.Split(file); base == workerConfig {
			worker := Target{Name: strings.ToLower(repositoryName), Kind: "worker", Path: path.Clean(directory)}
			if worker.Path != "." {
				worker.Name = path.Base(worker.Path)
			}
			workers = append(workers, worker)
		}
	}
	if s.App != nil && (len(workers) > 0 || len(s.Go) > 0) {
		return nil, errors.New("a repository with a macOS app has neither Workers nor Go products")
	}
	var products []Product
	switch {
	case s.App != nil:
		if !binary.MatchString(s.App.Name) {
			return nil, fmt.Errorf("invalid app name %q", s.App.Name)
		}
		products = append(products, Product{Kind: App, Directory: ".", InitialVersion: s.InitialVersion, shipped: shipped,
			Targets: []Target{{Name: s.App.Name, Kind: "app"}}})
	case len(workers) > 0:
		if len(s.Go) > 0 {
			return nil, errors.New("a repository has either Workers or Go products")
		}
		if s.Image != nil {
			image, err := s.Image.target()
			if err != nil {
				return nil, err
			}
			workers = append(workers, image)
		}
		products = append(products, Product{Kind: Workers, Directory: ".", Targets: workers, shipped: shipped})
	case len(s.Go) > 0:
		for _, entry := range s.Go {
			product, err := entry.product(repositoryName)
			if err != nil {
				return nil, err
			}
			products = append(products, product)
		}
	case slices.Contains(files, bakeFile):
		products = append(products, Product{Kind: Images, Directory: ".", InitialVersion: s.InitialVersion, shipped: shipped,
			Targets: []Target{{Name: repositoryName, Kind: "bake", Path: bakeFile}}})
	}
	for _, entry := range s.Data {
		if !name.MatchString(entry.Name) || !validPath(entry.Directory) {
			return nil, fmt.Errorf("data needs a name and a directory, found %q and %q", entry.Name, entry.Directory)
		}
		excluded, err := within(entry.Directory, notShippedData, entry.NotShipped)
		if err != nil {
			return nil, err
		}
		products = append(products, Product{Name: entry.Name, Kind: Data, Directory: entry.Directory, OnPush: entry.OnPush,
			Targets: []Target{{Name: entry.Name, Kind: "data", Path: entry.Directory}},
			// Only paths are left out: a file of any name can be content.
			shipped: paths{include: []string{entry.Directory}, exclude: excluded, excludeFile: func(string) bool { return false }}})
	}
	return products, unique(products)
}

// within returns the paths that a product does not ship, relative to the repository.
func within(directory string, defaults, own []string) ([]string, error) {
	excluded := []string{}
	for _, value := range slices.Concat(defaults, own) {
		if !validPath(value) {
			return nil, fmt.Errorf("invalid not-shipped path %q", value)
		}
		excluded = append(excluded, path.Join(directory, value))
	}
	return excluded, nil
}

func validInitial(value string) error {
	if value != "" && !version.Stable(value) {
		return fmt.Errorf("the initial version must look like %s", version.First)
	}
	return nil
}

// unique keeps releases, artifacts and channels of different products apart.
func unique(products []Product) error {
	names, targets := map[string]bool{}, map[string]bool{}
	for _, product := range products {
		if names[product.Name] {
			return fmt.Errorf("several products are called %q", product.Name)
		}
		names[product.Name] = true
		for _, target := range product.Targets {
			if targets[target.Name] {
				return fmt.Errorf("several artifacts are called %q", target.Name)
			}
			targets[target.Name] = true
		}
	}
	return nil
}

func (s imageSettings) target() (Target, error) {
	result := Target{Name: s.Name, Kind: "image", Path: s.BakeFile, Smoke: s.Smoke}
	if result.Path == "" {
		result.Path = bakeFile
	}
	if len(result.Smoke) == 0 {
		result.Smoke = []string{"", "--version"}
	}
	if !name.MatchString(result.Name) || !validPath(result.Path) {
		return result, fmt.Errorf("an image needs a name and a Bake file, found %q and %q", result.Name, result.Path)
	}
	return result, nil
}

func (s goSettings) product(repositoryName string) (Product, error) {
	result := Product{Name: s.Product, Kind: Go, Directory: s.Directory, InitialVersion: s.InitialVersion}
	if err := validInitial(s.InitialVersion); err != nil {
		return result, err
	}
	if result.Directory == "" {
		result.Directory = "."
	}
	if !validPath(result.Directory) {
		return result, fmt.Errorf("invalid module directory %q", s.Directory)
	}
	if s.Product != "" && !name.MatchString(s.Product) {
		return result, fmt.Errorf("invalid product name %q", s.Product)
	}
	packages := slices.Clone(s.Images)
	if s.CLI != "" {
		packages = append(packages, s.CLI)
	}
	switch {
	case s.Provider != "" && (len(packages) > 0 || !name.MatchString(s.Provider)):
		return result, errors.New("name a provider alone, such as quadlet")
	case s.Provider != "":
		result.Targets = []Target{{Name: Provider + s.Provider, Kind: "provider", Path: result.Directory}}
	case len(packages) == 0:
		return result, errors.New("name a provider, a cli package, or image packages, such as ./cmd/app")
	case s.Product == "" && len(s.Images) > 1:
		return result, errors.New("several images need a product name")
	}
	// A single target carries the product's name, so a scaffolded ./cmd/app does not release a binary called app.
	target := func(kind, goPath string) {
		targetName := path.Base(goPath)
		if len(packages) == 1 {
			targetName = s.Product
			if targetName == "" {
				targetName = repositoryName
			}
		}
		result.Targets = append(result.Targets, Target{Name: targetName, Kind: kind, Path: goPath})
	}
	if s.CLI != "" {
		target("cli", s.CLI)
	}
	for _, image := range s.Images {
		target("image", image)
	}
	for _, target := range result.Targets {
		if !binary.MatchString(target.Name) {
			return result, fmt.Errorf("invalid target name %q", target.Name)
		}
		if target.Kind != "provider" && (!goPackage.MatchString(target.Path) || strings.Contains(target.Path, "..")) {
			return result, fmt.Errorf("invalid Go package %q", target.Path)
		}
	}
	var err error
	result.shipped, err = shippedGo(result.Directory, s.NotShipped)
	return result, err
}

func shippedGo(directory string, notShipped []string) (paths, error) {
	excluded, err := within(directory, notShippedGo, notShipped)
	return paths{include: []string{directory}, exclude: excluded, excludeFile: func(name string) bool {
		return strings.HasSuffix(name, ".md") || strings.HasSuffix(name, "_test.go")
	}}, err
}

// Module is a Go module below the root of its repository that others only import. Go finds its versions by tags that
// start with the directory. Other files than tests ship, because a package can embed them.
func Module(directory string) (Product, error) {
	if directory == "." || !validPath(directory) {
		return Product{}, fmt.Errorf("invalid module directory %q", directory)
	}
	shipped, err := shippedGo(directory, nil)
	return Product{Name: directory, Kind: Go, Directory: directory, shipped: shipped}, err
}
