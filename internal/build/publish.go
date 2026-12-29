package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/sphr2k/ci/internal/plan"
	"github.com/sphr2k/ci/internal/product"
	"github.com/sphr2k/ci/internal/record"
)

// sbomLimit is far above every published inventory.
const sbomLimit = 64 << 20

// Packages are the Workers or the data of a product in a plan.
func Packages(planned plan.Plan, name string) ([]Package, error) {
	at := slices.IndexFunc(planned.Products, func(product plan.Product) bool { return product.Name == name })
	if at < 0 {
		return nil, fmt.Errorf("the plan has no product %q", name)
	}
	var result []Package
	for _, target := range planned.Products[at].Build {
		if item := (Package{Name: target.Name, Kind: target.Kind, Path: target.Path}); item.ArtifactType() != "" {
			result = append(result, item)
		}
	}
	if len(result) == 0 {
		return nil, errors.New("the plan builds no packages")
	}
	return result, nil
}

// WorkerImage is the image that a plan builds together with the Workers of the repository.
func WorkerImage(planned plan.Plan) (product.Target, error) {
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

// PackageStore is where packages go.
type PackageStore interface {
	// PushPackage stores an archive without a tag and returns its digest.
	PushPackage(ctx context.Context, repository, artifactType, archive string) (string, error)
}

// AttestPackage signs the evidence of a stored package, REPOSITORY@DIGEST, with this inventory.
type AttestPackage func(ctx context.Context, name, image string, sbom json.RawMessage) error

// PublishPackages stores the packages in a directory and signs their evidence. It treats them as data and never runs what is
// in them. Source is the repository they were built from. The result maps their names to REPOSITORY@DIGEST.
func PublishPackages(ctx context.Context, store PackageStore, attest AttestPackage, source string, packages []Package, directory string) (map[string]string, error) {
	var expected []string
	for _, item := range packages {
		expected = append(expected, item.Archive(directory), item.SBOM(directory))
	}
	if err := exactly(directory, expected); err != nil {
		return nil, err
	}
	result := map[string]string{}
	var lock sync.Mutex
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(4)
	for _, item := range packages {
		group.Go(func() error {
			image, err := publishPackage(ctx, store, attest, source, item, directory)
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

func publishPackage(ctx context.Context, store PackageStore, attest AttestPackage, source string, item Package, directory string) (string, error) {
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
	repository := record.Place(record.Packages, source, item.Name)
	digest, err := store.PushPackage(ctx, repository, item.ArtifactType(), item.Archive(directory))
	if err != nil {
		return "", err
	}
	image := repository + "@" + digest
	return image, attest(ctx, item.Name, image, document)
}
