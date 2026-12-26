package deliver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/sphr2k/ci/internal/attest"
	"github.com/sphr2k/ci/internal/build"
	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/proof"
	"github.com/sphr2k/ci/internal/record"
	"github.com/sphr2k/ci/internal/registry"
)

// sbomLimit is far above every published inventory.
const sbomLimit = 64 << 20

// Packages are the Workers or the data of a product in a plan.
func Packages(planned plan.Plan, name string) ([]build.Package, error) {
	at := slices.IndexFunc(planned.Products, func(product plan.Product) bool { return product.Name == name })
	if at < 0 {
		return nil, fmt.Errorf("the plan has no product %q", name)
	}
	var result []build.Package
	for _, target := range planned.Products[at].Build {
		if item := (build.Package{Name: target.Name, Kind: target.Kind, Path: target.Path}); item.ArtifactType() != "" {
			result = append(result, item)
		}
	}
	if len(result) == 0 {
		return nil, errors.New("the plan builds no packages")
	}
	return result, nil
}

// Container is the image that a plan builds together with the Workers of the repository.
func Container(planned plan.Plan) (product.Target, error) {
	for _, item := range planned.Products {
		if item.Kind != product.Workers {
			continue
		}
		if at := slices.IndexFunc(item.Build, func(target product.Target) bool { return target.Kind == "image" }); at >= 0 {
			return item.Build[at], nil
		}
	}
	return product.Target{}, errors.New("the plan builds no image for Workers")
}

// PublishPackages stores the packages in a directory and signs their evidence. It treats them as data and never runs what is
// in them. The result maps their names to REPOSITORY@DIGEST.
func PublishPackages(ctx context.Context, issuer proof.Issuer, store *registry.Client, job attest.Job, packages []build.Package, directory string) (map[string]string, error) {
	var expected []string
	for _, item := range packages {
		expected = append(expected, item.Archive(directory), item.SBOM(directory))
	}
	if err := build.Exactly(directory, expected); err != nil {
		return nil, err
	}
	result := map[string]string{}
	var lock sync.Mutex
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(4)
	for _, item := range packages {
		group.Go(func() error {
			image, err := publishPackage(ctx, issuer, store, job, item, directory)
			if err != nil {
				return fmt.Errorf("%s: %w", item.Name, err)
			}
			lock.Lock()
			defer lock.Unlock()
			result[item.Name] = image
			return nil
		})
	}
	return result, group.Wait()
}

func publishPackage(ctx context.Context, issuer proof.Issuer, store *registry.Client, job attest.Job, item build.Package, directory string) (string, error) {
	info, err := os.Stat(item.SBOM(directory))
	if err != nil {
		return "", err
	}
	if info.Size() > sbomLimit {
		return "", errors.New("the inventory is too large")
	}
	document, err := os.ReadFile(item.SBOM(directory))
	if err != nil {
		return "", err
	}
	repository := record.Place(record.Packages, job.Repository, item.Name)
	digest, err := store.PushPackage(ctx, repository, item.ArtifactType(), item.Archive(directory))
	if err != nil {
		return "", err
	}
	image := repository + "@" + digest
	return image, Attest(ctx, issuer, store, job, item.Name, image, "", func(context.Context, string) (json.RawMessage, error) { return document, nil })
}
