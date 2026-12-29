package record

import (
	"context"
	"errors"
	"testing"
)

// shelf describes the artifacts of one release.
type shelf struct{ Release }

func (s shelf) Describe(_ context.Context, repository, digest string) (string, map[string]string, error) {
	for _, artifact := range s.Artifacts {
		if artifact.Repository == repository && artifact.Digest == digest {
			return artifact.MediaType, artifact.Platforms, nil
		}
	}
	return "", nil, errors.New("no such artifact")
}

func TestAssembleGivesThePublishedRecord(t *testing.T) {
	for name, repository := range map[string]string{"platform-v0.13.0": "sphr2k/platform", "quadlet-provider-v0.1.1": "sphr2k/platform", "mcp-v0.4.0": "sphr2k/mcp", "images": "example/app"} {
		want, err := Decode(read(t, name), repository)
		if err != nil {
			t.Fatal(err)
		}
		components := map[string]Component{}
		for name, artifact := range want.Artifacts {
			components[name] = Component{artifact.Signer.Workflow, artifact.Repository + "@" + artifact.Digest}
		}
		base := want
		base.Artifacts = nil
		got, err := Assemble(t.Context(), shelf{want}, base, components)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		one, _ := want.Encode()
		if other, err := got.Encode(); err != nil || string(one) != string(other) {
			t.Errorf("%s: another record, %v", name, err)
		}
		// A builder of another kind of release does not fit.
		for name, component := range components {
			component.Builder = Finalizer
			components[name] = component
		}
		if _, err := Assemble(t.Context(), shelf{want}, base, components); err == nil {
			t.Errorf("%s: accepted another builder", name)
		}
	}
}
