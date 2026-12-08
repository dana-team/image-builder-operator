package imagebuild

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	buildv1alpha1 "github.com/dana-team/image-builder-operator/api/v1alpha1"
	distref "github.com/distribution/reference"
	shipwright "github.com/shipwright-io/build/pkg/apis/build/v1beta1"
	"k8s.io/utils/ptr"
)

func (r *Reconciler) getLastBuildRun(ctx context.Context, ib *buildv1alpha1.ImageBuild) (*shipwright.BuildRun, error) {
	if ib.Status.LastBuildRunRef == "" {
		return nil, nil
	}

	br := &shipwright.BuildRun{}
	key := client.ObjectKey{Namespace: ib.Namespace, Name: ib.Status.LastBuildRunRef}
	if err := r.Get(ctx, key, br); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return nil, fmt.Errorf("failed to get BuildRun %q: %w", key.Name, err)
		}

		// The BuildRun informer may lag behind the ImageBuild status update that
		// records its name. Confirm cache misses against the API before treating
		// the BuildRun as absent.
		reader := r.APIReader
		if reader == nil {
			reader = r.Client
		}
		if err := reader.Get(ctx, key, br); err != nil {
			if client.IgnoreNotFound(err) == nil {
				return nil, nil
			}
			return nil, fmt.Errorf("failed to confirm BuildRun %q: %w", key.Name, err)
		}
	}

	return br, nil
}

// getOrCreateBuildRun gets or creates a BuildRun owned by the given ImageBuild.
func (r *Reconciler) getOrCreateBuildRun(
	ctx context.Context,
	ib *buildv1alpha1.ImageBuild,
	desired *shipwright.BuildRun,
) (*shipwright.BuildRun, error) {
	existing := &shipwright.BuildRun{}
	key := client.ObjectKeyFromObject(desired)
	if err := r.Get(ctx, key, existing); err == nil {
		if !metav1.IsControlledBy(existing, ib) {
			return nil, &controllerutil.AlreadyOwnedError{Object: existing}
		}
		return existing, nil
	} else if client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("failed to get BuildRun %q: %w", key.Name, err)
	}

	if err := controllerutil.SetControllerReference(ib, desired, r.Scheme); err != nil {
		return nil, fmt.Errorf("failed to set controller reference on BuildRun %q: %w", desired.Name, err)
	}
	if err := r.Create(ctx, desired); err != nil {
		return nil, fmt.Errorf("failed to create BuildRun %q: %w", desired.Name, err)
	}

	return desired, nil
}

// computeLatestImage returns the image reference for a successful BuildRun,
// preferring digest over tag; returns empty if neither is available.
func computeLatestImage(ib *buildv1alpha1.ImageBuild, br *shipwright.BuildRun) string {
	image := ib.Spec.Output.Image
	if br.Status.BuildSpec != nil && br.Status.BuildSpec.Output.Image != "" {
		image = br.Status.BuildSpec.Output.Image
	}
	if br.Spec.Output != nil && br.Spec.Output.Image != "" {
		image = br.Spec.Output.Image
	}
	if br.Status.Output != nil && br.Status.Output.Digest != "" {
		if parsed, err := distref.ParseAnyReference(image); err == nil {
			if _, digested := parsed.(distref.Digested); digested {
				return image
			}
		}
		return image + "@" + br.Status.Output.Digest
	}
	if isTagOrDigestPresent(image) {
		return image
	}
	return ""
}

func newBuildRun(ib *buildv1alpha1.ImageBuild, counter int64) *shipwright.BuildRun {
	return &shipwright.BuildRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      buildRunNameFor(ib, counter),
			Namespace: ib.Namespace,
			Labels: map[string]string{
				buildv1alpha1.LabelKeyParentImageBuild: ib.Name,
			},
		},
		Spec: shipwright.BuildRunSpec{
			Build: shipwright.ReferencedBuild{
				Name: ptr.To(buildNameFor(ib)),
			},
		},
	}
}

func buildRunNameFor(ib *buildv1alpha1.ImageBuild, counter int64) string {
	return fmt.Sprintf("%s-buildrun-%d", ib.Name, counter)
}

func validateOutputImage(image string) error {
	named, err := distref.ParseNormalizedNamed(image)
	if err != nil {
		return fmt.Errorf("%w %q: invalid image reference: %w", errInvalidOutputImage, image, err)
	}
	if !distref.IsNameOnly(named) {
		return fmt.Errorf("%w %q: image reference must not include a tag or digest", errInvalidOutputImage, image)
	}
	return nil
}

func nextCounter(current int64) int64 {
	if current < 0 {
		return 1
	}
	return current + 1
}

func isTagOrDigestPresent(image string) bool {
	parsed, err := distref.ParseNormalizedNamed(image)
	if err != nil {
		return false
	}
	if _, ok := parsed.(distref.Digested); ok {
		return true
	}
	return !distref.IsNameOnly(parsed)
}
