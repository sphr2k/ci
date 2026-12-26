package proof

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/sphr2k/ci/evidence"
	"github.com/sphr2k/ci/internal/attest"
)

// Predicate types of the statements.
const (
	provenance = attest.Provenance
	testResult = "https://in-toto.io/attestation/test-result/v0.1"
	sbom       = "https://spdx.dev/Document/v2.3"
)

type provenancePredicate struct {
	BuildDefinition struct {
		BuildType          string
		ExternalParameters struct {
			Workflow struct{ Path, Ref, Repository string }
		}
		ResolvedDependencies []struct {
			URI    string
			Digest struct{ GitCommit string }
		}
	}
	RunDetails struct {
		Builder  struct{ ID string }
		Metadata struct{ InvocationID string }
	}
}

func (c Checker) provenance(ctx context.Context, s subject, from origin) error {
	return c.each(ctx, s, from, provenance, func(claims evidence.Claims) error { return checkProvenance(claims, from) })
}

// each accepts the statements of one type only if all of them pass.
func (c Checker) each(ctx context.Context, s subject, from origin, predicateType string, accept func(evidence.Claims) error) error {
	found, err := c.statements(ctx, s, from, predicateType)
	if err != nil {
		return err
	}
	for _, claims := range found {
		if err := accept(claims); err != nil {
			return err
		}
	}
	return nil
}

// checkProvenance compares the statement with the certificate, which the signer cannot choose.
func checkProvenance(claims evidence.Claims, from origin) error {
	var p provenancePredicate
	if err := json.Unmarshal(claims.Predicate, &p); err != nil {
		return fmt.Errorf("provenance: %w", err)
	}
	source := github + from.repository
	caller := p.BuildDefinition.ExternalParameters.Workflow
	if p.BuildDefinition.BuildType != "https://actions.github.io/buildtypes/workflow/v1" || caller.Repository != source || caller.Ref != main ||
		caller.Path == "" || claims.CallerWorkflow != source+"/"+caller.Path+"@"+main {
		return errors.New("provenance: names another calling workflow")
	}
	sources := 0
	for _, dependency := range p.BuildDefinition.ResolvedDependencies {
		if dependency.URI == "git+"+source+"@"+main {
			sources++
			if dependency.Digest.GitCommit != from.source {
				return errors.New("provenance: names another commit")
			}
		}
	}
	if sources != 1 {
		return errors.New("provenance: does not name the source once")
	}
	if p.RunDetails.Builder.ID != claims.Signer || p.RunDetails.Metadata.InvocationID != claims.RunInvocation {
		return errors.New("provenance: names another builder or run")
	}
	return nil
}

type testPredicate struct {
	Result        string          `json:"result"`
	Configuration []configuration `json:"configuration"`
	URL           string          `json:"url"`
	Passed        []string        `json:"passedTests"`
	Warned        []string        `json:"warnedTests"`
	Failed        []string        `json:"failedTests"`
}

type configuration struct {
	URI    string            `json:"uri"`
	Digest map[string]string `json:"digest,omitempty"`
}

// passed is the statement that exactly these tests have passed.
func passed(from origin, names []string) testPredicate {
	return testPredicate{Result: "PASSED", URL: from.invocation(), Passed: slices.Sorted(slices.Values(names)), Warned: []string{}, Failed: []string{},
		Configuration: []configuration{{"git+" + github + from.repository, map[string]string{"gitCommit": from.source}}, {URI: from.signer.Workflow + "@" + from.signer.Revision}}}
}

func (c Checker) tests(ctx context.Context, s subject, from origin, names []string) error {
	return c.each(ctx, s, from, testResult, func(claims evidence.Claims) error { return checkTests(claims, from, names) })
}

// checkTests requires exactly these passed tests. A missing one fails as well as an unknown one.
func checkTests(claims evidence.Claims, from origin, names []string) error {
	var got testPredicate
	if err := json.Unmarshal(claims.Predicate, &got); err != nil {
		return fmt.Errorf("test result: %w", err)
	}
	want := passed(from, names)
	if got.Result != want.Result || len(got.Warned) != 0 || len(got.Failed) != 0 || !slices.Equal(got.Passed, want.Passed) {
		return fmt.Errorf("test result: %s with %q, want %q", got.Result, got.Passed, want.Passed)
	}
	if got.URL != want.URL || !reflect.DeepEqual(got.Configuration, want.Configuration) {
		return errors.New("test result: names another run, commit or workflow")
	}
	return nil
}

type sbomPredicate struct {
	Version  string `json:"spdxVersion"`
	Packages []struct {
		Name      string
		Version   string `json:"versionInfo"`
		Checksums []struct{ Algorithm, ChecksumValue string }
		Refs      []struct {
			Type    string `json:"referenceType"`
			Locator string `json:"referenceLocator"`
		} `json:"externalRefs"`
	}
}

func (c Checker) inventory(ctx context.Context, s subject, from origin) (sbomPredicate, error) {
	found, err := c.statements(ctx, s, from, sbom)
	if err != nil {
		return sbomPredicate{}, err
	}
	return onlySBOM(found)
}

// onlySBOM returns the SBOM of a run. All its statements have to be the same one.
func onlySBOM(found []evidence.Claims) (result sbomPredicate, err error) {
	var first any
	for i, claims := range found {
		var document any
		if err := json.Unmarshal(claims.Predicate, &document); err != nil {
			return result, fmt.Errorf("SBOM: %w", err)
		}
		if i == 0 {
			first = document
		} else if !reflect.DeepEqual(first, document) {
			return result, errors.New("SBOM: several different ones for the same run")
		}
	}
	if err := json.Unmarshal(found[0].Predicate, &result); err != nil {
		return result, fmt.Errorf("SBOM: %w", err)
	}
	if result.Version != "SPDX-2.3" {
		return result, fmt.Errorf("SBOM: unexpected version %q", result.Version)
	}
	return result, nil
}

// namesPackage requires at least one package with its version.
func (d sbomPredicate) namesPackage() error {
	for _, p := range d.Packages {
		for _, ref := range p.Refs {
			if strings.TrimSpace(p.Version) != "" && ref.Type == "purl" && strings.HasPrefix(ref.Locator, "pkg:") {
				return nil
			}
		}
	}
	return errors.New("SBOM: names no package with a version")
}

// lists requires exactly the platforms of an index.
func (d sbomPredicate) lists(platforms map[string]string) error {
	got := map[string]string{}
	for _, p := range d.Packages {
		if len(p.Checksums) == 1 && p.Checksums[0].Algorithm == "SHA256" {
			got[p.Name] = "sha256:" + p.Checksums[0].ChecksumValue
		}
	}
	if len(got) != len(d.Packages) || !maps.Equal(got, platforms) {
		return errors.New("SBOM: lists other platforms than the index")
	}
	return nil
}
