package evidence

import (
	"context"
	"errors"
	"fmt"

	"golang.org/x/sync/errgroup"
)

// BundleType is the media type of the Sigstore bundles that GitHub issues.
const BundleType = "application/vnd.dev.sigstore.bundle.v0.3+json"

// An artifact that is built again without a change keeps its digest and collects
// the evidence of every release.
const (
	maxBundles      = 2048
	parallelBundles = 8
)

// Bundles fetches every Sigstore bundle attached to the image. It fails if one
// of them cannot be read or belongs to another image, so that a registry error
// never looks like less evidence.
func (i *Image) Bundles(ctx context.Context) ([]*Bundle, error) {
	referrers, err := i.Referrers(ctx, BundleType)
	if err != nil {
		return nil, err
	}
	if len(referrers) == 0 {
		return nil, SignatureMissing
	}
	if len(referrers) > maxBundles {
		return nil, EvidenceInvalid.wrap(fmt.Errorf("%d bundles attached, at most %d are supported", len(referrers), maxBundles))
	}
	bundles := make([]*Bundle, len(referrers))
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(parallelBundles)
	for n, referrer := range referrers {
		group.Go(func() error {
			b, err := i.Bundle(ctx, referrer)
			if err != nil {
				return err
			}
			if b.Subject != i.digest || b.ArtifactType != BundleType || b.MediaType != BundleType {
				return EvidenceInvalid.wrap(fmt.Errorf("bundle %s does not belong to %s", referrer.Digest, i.digest))
			}
			bundles[n] = b
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	return bundles, nil
}

// Attestations verifies the bundles of one predicate type and returns the
// claims of one GitHub run attempt. An image that was built again without a
// change also carries the evidence of earlier attempts. An empty invocation
// selects all.
//
// Several claims can remain. The caller has to accept each of them, otherwise
// conflicting evidence passes. Bundles of other signers are ignored. If none is
// left, the error says why the last one was refused.
func (i *Image) Attestations(ctx context.Context, bundles []*Bundle, s Signer, predicateType, invocation string) ([]Claims, error) {
	var found []Claims
	refused := error(SignatureMissing)
	for _, b := range bundles {
		if b.PredicateType != predicateType {
			continue
		}
		c, err := i.Verify(ctx, b, s)
		if errors.Is(err, TrustUnavailable) {
			return nil, err
		}
		if err != nil {
			refused = err
			continue
		}
		if c.PredicateType != predicateType {
			refused = EvidenceInvalid.wrap(fmt.Errorf("signed predicate type is %q", c.PredicateType))
			continue
		}
		if invocation != "" && c.RunInvocation != invocation {
			refused = SignerMismatch.wrap(fmt.Errorf("signed by run %s", c.RunInvocation))
			continue
		}
		found = append(found, c)
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("%s: %w", predicateType, refused)
	}
	return found, nil
}
