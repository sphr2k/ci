package record

import (
	"fmt"
	"strings"
)

// Workflows whose identity is part of published records. Their file names cannot change.
const (
	Finalizer = workflowRoot + "release-finalize.yml"
	Qualifier = workflowRoot + "qualify-continuous.yml"
	Images    = workflowRoot + "images.yml"
	GoCLI     = workflowRoot + "go-cli.yml"
	GoImage   = workflowRoot + "go-oci.yml"
	Provider  = workflowRoot + "go-tofu-provider.yml"
	Packages  = workflowRoot + "build-oci-packages.yml"
	Docker    = workflowRoot + "docker-oci.yml"
)

// kind is what a builder publishes.
type kind struct {
	schema     Schema
	mediaTypes []string
	// platforms are exact. Without them, the Bake file decides.
	platforms func(name string) []string
	// repository of an artifact with this name. Empty if the Bake file decides.
	repository func(source, name string) string
}

func exactly(platforms ...string) func(string) []string {
	return func(string) []string { return platforms }
}

// below puts an artifact below its source repository. The CLI and the only image of a repository have fixed places.
func below(source, name string) string {
	base := registry + strings.ToLower(source)
	switch name {
	case "cli":
		return base + "-cli"
	case "runtime":
		return base
	}
	return base + "/" + name
}

var kinds = map[string]kind{
	GoCLI:    {Versioned, []string{indexType}, exactly("darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64"), below},
	GoImage:  {Versioned, []string{indexType}, exactly("linux/amd64", "linux/arm64"), below},
	Provider: {Versioned, []string{indexType}, exactly("darwin/arm64", "linux/amd64", "linux/arm64"), below},
	Images:   {Versioned, []string{indexType, manifestType}, nil, func(string, string) string { return "" }},
	Packages: {Continuous, []string{manifestType}, exactly(), component},
	Docker:   {Continuous, []string{manifestType, indexType}, exactly("linux/amd64"), component},
}

// component has no fixed places.
func component(source, name string) string { return registry + strings.ToLower(source) + "/" + name }

// Claim is what a builder can say about its artifact before the release exists: a release with nothing in it, of the
// format that the builder belongs to. Version is empty for a channel.
func Claim(repository, source, version string, builder Signer) (Release, error) {
	known, found := kinds[builder.Workflow]
	if !found {
		return Release{}, fmt.Errorf("%q builds no artifacts", builder.Workflow)
	}
	result := Release{Schema: known.schema, Repository: repository, Source: source, Version: version, Signer: builder}
	switch {
	case known.schema == Continuous:
		result.Signer.Workflow = Qualifier
	case builder.Workflow != Images:
		result.Signer.Workflow = Finalizer
	}
	return result, nil
}

// Place is the registry repository of an artifact. It is empty if the builder does not fix it.
func Place(builder, source, name string) string {
	if known, found := kinds[builder]; found {
		return known.repository(source, name)
	}
	return ""
}

// Platforms are the platforms that a builder always publishes. They are empty if it does not fix them.
func Platforms(builder string) []string {
	if known, found := kinds[builder]; found && known.platforms != nil {
		return known.platforms("")
	}
	return nil
}
