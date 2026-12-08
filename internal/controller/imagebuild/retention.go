package imagebuild

import (
	"context"
	"fmt"
	"sort"

	buildv1alpha1 "github.com/dana-team/image-builder-operator/api/v1alpha1"
	shipwright "github.com/shipwright-io/build/pkg/apis/build/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func hasRetentionParams(r *buildv1alpha1.Retention) bool {
	if r == nil {
		return false
	}
	return r.FailedLimit != nil || r.SucceededLimit != nil ||
		r.TTLAfterFailed != nil || r.TTLAfterSucceeded != nil
}

// resolveRetention chooses retention for the Build reconciled from the ImageBuild and policy, or nil when none applies.
func resolveRetention(ib *buildv1alpha1.ImageBuild, policy *buildv1alpha1.ImageBuildPolicy) *buildv1alpha1.Retention {
	if ib.Spec.Retention != nil {
		if !hasRetentionParams(ib.Spec.Retention) {
			return nil
		}
		return ib.Spec.Retention
	}
	if policy != nil && hasRetentionParams(policy.Spec.Retention) {
		return policy.Spec.Retention
	}
	return nil
}

// newBuildRetention translates API retention into the reconciled Build's retention spec, or nil when r is nil.
func newBuildRetention(r *buildv1alpha1.Retention) *shipwright.BuildRetention {
	if r == nil {
		return nil
	}
	retention := &shipwright.BuildRetention{}
	if r.FailedLimit != nil {
		retention.FailedLimit = ptr.To(uintFromNonNegativeInt32(*r.FailedLimit))
	}
	if r.SucceededLimit != nil {
		retention.SucceededLimit = ptr.To(uintFromNonNegativeInt32(*r.SucceededLimit))
	}
	if r.TTLAfterFailed != nil {
		retention.TTLAfterFailed = ptr.To(*r.TTLAfterFailed)
	}
	if r.TTLAfterSucceeded != nil {
		retention.TTLAfterSucceeded = ptr.To(*r.TTLAfterSucceeded)
	}
	return retention
}

func uintFromNonNegativeInt32(v int32) uint {
	if v < 0 {
		return 0
	}
	return uint(v)
}

func (r *Reconciler) reconcileBuildRunRetention(ctx context.Context, ib *buildv1alpha1.ImageBuild) error {
	buildRuns := &shipwright.BuildRunList{}
	if err := r.List(ctx, buildRuns, client.InNamespace(ib.Namespace), client.MatchingLabels{
		buildv1alpha1.LabelKeyParentImageBuild: ib.Name,
	}); err != nil {
		return fmt.Errorf("failed to list BuildRuns for ImageBuild %q: %w", ib.Name, err)
	}

	build := &shipwright.Build{}
	key := client.ObjectKey{Namespace: ib.Namespace, Name: buildNameFor(ib)}
	if err := r.Get(ctx, key, build); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get Build retention for ImageBuild %q: %w", ib.Name, err)
	}

	var succeeded, failed []*shipwright.BuildRun
	for i := range buildRuns.Items {
		buildRun := &buildRuns.Items[i]
		if !metav1.IsControlledBy(buildRun, ib) {
			continue
		}
		if isActiveBuildRun(buildRun) {
			continue
		}
		if buildRun.IsSuccessful() {
			succeeded = append(succeeded, buildRun)
		} else {
			failed = append(failed, buildRun)
		}
		if err := r.deleteCompletedBuild(ctx, ib, buildRun); err != nil {
			return err
		}
	}
	if err := r.deleteOrphanedBuilds(ctx, ib); err != nil {
		return err
	}

	if build.Spec.Retention == nil {
		return nil
	}
	if err := r.pruneBuildRuns(ctx, ib, succeeded, build.Spec.Retention.SucceededLimit); err != nil {
		return err
	}
	return r.pruneBuildRuns(ctx, ib, failed, build.Spec.Retention.FailedLimit)
}

func (r *Reconciler) deleteOrphanedBuilds(ctx context.Context, ib *buildv1alpha1.ImageBuild) error {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	builds := &shipwright.BuildList{}
	if err := reader.List(ctx, builds, client.InNamespace(ib.Namespace), client.MatchingLabels{
		buildv1alpha1.LabelKeyParentImageBuild: ib.Name,
	}); err != nil {
		return fmt.Errorf("failed to list Builds for ImageBuild %q: %w", ib.Name, err)
	}
	buildRuns := &shipwright.BuildRunList{}
	if err := reader.List(ctx, buildRuns, client.InNamespace(ib.Namespace)); err != nil {
		return fmt.Errorf("failed to list BuildRuns for orphan cleanup: %w", err)
	}
	referenced := make(map[string]bool, len(buildRuns.Items)+2)
	for i := range buildRuns.Items {
		referenced[buildRuns.Items[i].Spec.BuildName()] = true
	}
	counter := nextCounter(ib.Status.BuildRunCounter)
	if len(ib.Status.PendingRebuildRequests) > 0 {
		name := uniqueBuildName(ib.Name, "rebuild", ib.Status.PendingRebuildRequests[0].ID, counter, 57)
		referenced[name+"-build"] = true
	}
	if ib.Status.OnPush != nil && ib.Status.OnPush.Pending != nil {
		name := uniqueBuildName(ib.Name, "onpush", ib.Status.OnPush.Pending.CommitSHA, counter, 57)
		referenced[name+"-build"] = true
	}
	for i := range builds.Items {
		build := &builds.Items[i]
		if build.Name == buildNameFor(ib) || referenced[build.Name] || !metav1.IsControlledBy(build, ib) {
			continue
		}
		if err := r.Delete(ctx, build); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to delete orphaned Build %q: %w", build.Name, err)
		}
	}
	return nil
}

func (r *Reconciler) deleteCompletedBuild(
	ctx context.Context,
	ib *buildv1alpha1.ImageBuild,
	br *shipwright.BuildRun,
) error {
	buildName := br.Spec.BuildName()
	if buildName == "" || buildName == buildNameFor(ib) {
		return nil
	}
	build := &shipwright.Build{}
	if err := r.Get(ctx, client.ObjectKey{Name: buildName, Namespace: ib.Namespace}, build); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get completed Build %q: %w", buildName, err)
	}
	if !metav1.IsControlledBy(build, ib) {
		return nil
	}
	if err := r.Delete(ctx, build); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete completed Build %q: %w", buildName, err)
	}
	return nil
}

func (r *Reconciler) pruneBuildRuns(
	ctx context.Context,
	ib *buildv1alpha1.ImageBuild,
	buildRuns []*shipwright.BuildRun,
	limit *uint,
) error {
	if limit == nil || uint(len(buildRuns)) <= *limit {
		return nil
	}
	sort.Slice(buildRuns, func(i, j int) bool {
		return buildRunCompletionTime(buildRuns[i]).After(buildRunCompletionTime(buildRuns[j]).Time)
	})
	for _, buildRun := range buildRuns[*limit:] {
		if buildRun.Name == ib.Status.LastBuildRunRef {
			continue
		}
		if err := r.Delete(ctx, buildRun); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to delete retained BuildRun %q for ImageBuild %q: %w", buildRun.Name, ib.Name, err)
		}
	}
	return nil
}

func buildRunCompletionTime(br *shipwright.BuildRun) metav1.Time {
	if br.Status.CompletionTime != nil {
		return *br.Status.CompletionTime
	}
	return br.CreationTimestamp
}
