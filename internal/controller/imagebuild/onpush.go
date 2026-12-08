package imagebuild

import (
	"context"
	"fmt"
	"strings"
	"time"

	buildv1alpha1 "github.com/dana-team/image-builder-operator/api/v1alpha1"
	distref "github.com/distribution/reference"
	shipwright "github.com/shipwright-io/build/pkg/apis/build/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	onPushDebounce    = 10 * time.Second
	onPushMinInterval = 30 * time.Second
)

// reconcileOnPushBuildRun handles the push-trigger rebuild flow: debounce, duplicate
// commit detection, active-run check, and BuildRun creation.
func (r *Reconciler) reconcileOnPushBuildRun(
	ctx context.Context,
	ib *buildv1alpha1.ImageBuild,
) (*shipwright.BuildRun, *time.Duration, error) {
	if !isRebuildEnabled(ib) {
		return nil, nil, nil
	}
	event := ib.Status.OnPush.Pending[0]
	if isRecordedPush(ib.Status.OnPush, event) {
		if err := r.dropDuplicatePendingPush(ctx, ib, event); err != nil {
			return nil, nil, err
		}
		return nil, nil, nil
	}

	if remaining := remainingWait(ib); remaining != nil {
		return nil, remaining, nil
	}

	activeBuildRun, err := r.getActiveBuildRun(ctx, ib)
	if err != nil || activeBuildRun != nil {
		return activeBuildRun, nil, err
	}

	return r.ensureOnPushBuildRun(ctx, ib, event)
}

func isRecordedPush(status *buildv1alpha1.ImageBuildOnPushStatus, event buildv1alpha1.ImageBuildOnPushEvent) bool {
	if last := status.LastTriggeredBuildRun; last != nil && last.Ref == event.Ref && last.CommitSHA == event.CommitSHA {
		return true
	}
	for _, completed := range status.Completed {
		if completed.Ref == event.Ref && completed.CommitSHA == event.CommitSHA {
			return true
		}
	}
	return false
}

func (r *Reconciler) dropDuplicatePendingPush(
	ctx context.Context, ib *buildv1alpha1.ImageBuild, event buildv1alpha1.ImageBuildOnPushEvent,
) error {
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &buildv1alpha1.ImageBuild{}
		key := types.NamespacedName{Name: ib.Name, Namespace: ib.Namespace}
		if err := r.Get(ctx, key, latest); err != nil {
			return fmt.Errorf("failed to refresh ImageBuild before dropping duplicate: %w", err)
		}
		if latest.Status.OnPush == nil || len(latest.Status.OnPush.Pending) == 0 ||
			latest.Status.OnPush.Pending[0].Ref != event.Ref || latest.Status.OnPush.Pending[0].CommitSHA != event.CommitSHA {
			return nil
		}
		orig := latest.DeepCopy()
		latest.Status.OnPush.Pending = latest.Status.OnPush.Pending[1:]
		statusPatch := client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})
		if err := r.Status().Patch(ctx, latest, statusPatch); err != nil {
			return fmt.Errorf("failed to drop duplicate pending push: %w", err)
		}
		*ib = *latest
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to drop duplicate pending push: %w", err)
	}
	return nil
}

func (r *Reconciler) ensureOnPushLabel(ctx context.Context, ib *buildv1alpha1.ImageBuild) error {
	desired := "false"
	if ib.Spec.Rebuild != nil && ib.Spec.Rebuild.Mode == buildv1alpha1.ImageBuildRebuildModeOnPush {
		desired = "true"
	}

	if ib.Labels == nil {
		ib.Labels = map[string]string{}
	}
	if ib.Labels[buildv1alpha1.LabelKeyOnPushEnabled] == desired {
		return nil
	}

	orig := ib.DeepCopy()
	ib.Labels[buildv1alpha1.LabelKeyOnPushEnabled] = desired

	if err := r.Patch(ctx, ib, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("failed to patch onpush label: %w", err)
	}

	return nil
}

func isRebuildEnabled(ib *buildv1alpha1.ImageBuild) bool {
	return ib.Spec.Rebuild != nil &&
		ib.Spec.Rebuild.Mode == buildv1alpha1.ImageBuildRebuildModeOnPush &&
		ib.Status.OnPush != nil &&
		len(ib.Status.OnPush.Pending) > 0
}

// remainingWait returns the remaining wait time if the pending commit is still
// within the debounce window or the minimum interval since the last trigger.
func remainingWait(ib *buildv1alpha1.ImageBuild) *time.Duration {
	receivedAt := ib.Status.OnPush.Pending[0].ReceivedAt.Time
	if !receivedAt.IsZero() {
		if remaining := time.Until(receivedAt.Add(onPushDebounce)); remaining > 0 {
			return &remaining
		}
	}

	if ib.Status.OnPush.LastTriggeredBuildRun != nil && !ib.Status.OnPush.LastTriggeredBuildRun.TriggeredAt.IsZero() {
		last := ib.Status.OnPush.LastTriggeredBuildRun.TriggeredAt.Time
		if remaining := time.Until(last.Add(onPushMinInterval)); remaining > 0 {
			return &remaining
		}
	}

	return nil
}

func (r *Reconciler) getActiveBuildRun(
	ctx context.Context,
	ib *buildv1alpha1.ImageBuild,
) (*shipwright.BuildRun, error) {
	active, err := r.getLastBuildRun(ctx, ib)
	if err != nil || active == nil {
		return nil, err
	}

	if metav1.IsControlledBy(active, ib) && isActiveBuildRun(active) {
		return active, nil
	}
	return nil, nil
}

// isActiveBuildRun reports whether the BuildRun is still in progress.
func isActiveBuildRun(br *shipwright.BuildRun) bool {
	cond := br.Status.GetCondition(shipwright.Succeeded)
	if cond == nil {
		return true
	}
	status := cond.GetStatus()
	return status != corev1.ConditionTrue && status != corev1.ConditionFalse
}

func (r *Reconciler) ensureOnPushBuildRun(
	ctx context.Context,
	ib *buildv1alpha1.ImageBuild,
	event buildv1alpha1.ImageBuildOnPushEvent,
) (*shipwright.BuildRun, *time.Duration, error) {
	counter := nextCounter(ib.Status.OnPush.TriggerCounter)
	desired := newBuildRun(ib, counter)
	desired.Name = fmt.Sprintf("%s-buildrun-onpush-%d", ib.Name, counter)
	desired.Labels[buildv1alpha1.LabelKeyRebuildMode] = string(buildv1alpha1.ImageBuildRebuildModeOnPush)
	outputImage, err := outputImageForPush(ib.Spec.Output.Image, event)
	if err != nil {
		return nil, nil, err
	}
	desired.Spec.Output = &shipwright.Image{Image: outputImage}

	br, _, err := r.getOrCreateBuildRun(ctx, ib, desired)
	if err != nil {
		return nil, nil, err
	}
	if err := r.patchOnPushTriggered(ctx, ib, br, counter, event); err != nil {
		return nil, nil, fmt.Errorf("failed to mark triggered for BuildRun %q: %w", desired.Name, err)
	}

	return br, nil, nil
}

func (r *Reconciler) captureRebuildRequest(ctx context.Context, ib *buildv1alpha1.ImageBuild) error {
	value, exists := ib.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest]
	if !exists {
		return nil
	}
	if value != "" && distref.TagRegexp.FindString(value) != value {
		return fmt.Errorf("%w: invalid output tag %q", errInvalidRebuildRequest, value)
	}
	for _, request := range ib.Status.PendingRebuildRequests {
		if request.Value == value {
			return r.clearRebuildRequestAnnotation(ctx, ib, value)
		}
	}
	orig := ib.DeepCopy()
	ib.Status.PendingRebuildRequests = append(ib.Status.PendingRebuildRequests, buildv1alpha1.ImageBuildRebuildRequest{
		Value: value, Source: ib.Spec.Source, BuildFile: ib.Spec.BuildFile, Output: ib.Spec.Output,
	})
	if err := r.Status().Patch(ctx, ib, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("failed to record rebuild request: %w", err)
	}
	return r.clearRebuildRequestAnnotation(ctx, ib, value)
}

func (r *Reconciler) clearRebuildRequestAnnotation(
	ctx context.Context, ib *buildv1alpha1.ImageBuild, value string,
) error {
	current := &buildv1alpha1.ImageBuild{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(ib), current); err != nil {
		return fmt.Errorf("failed to refresh ImageBuild before clearing rebuild request: %w", err)
	}
	if current.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest] != value {
		return nil
	}
	orig := current.DeepCopy()
	delete(current.Annotations, buildv1alpha1.AnnotationKeyRebuildRequest)
	if err := r.Patch(ctx, current, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("failed to clear rebuild request annotation: %w", err)
	}
	return nil
}

func (r *Reconciler) reconcileRebuildRequest(
	ctx context.Context, ib *buildv1alpha1.ImageBuild,
) (*shipwright.BuildRun, error) {
	if len(ib.Status.PendingRebuildRequests) == 0 {
		return nil, nil
	}
	active, err := r.getActiveBuildRun(ctx, ib)
	if err != nil || active != nil {
		return active, err
	}
	request := ib.Status.PendingRebuildRequests[0]
	requestBuild := ib.DeepCopy()
	requestBuild.Spec.Source = request.Source
	requestBuild.Spec.BuildFile = request.BuildFile
	requestBuild.Spec.Output = request.Output
	if requestBuild.Status.OnPush != nil {
		requestBuild.Status.OnPush.Pending = nil
	}
	policy := &buildv1alpha1.ImageBuildPolicy{}
	if err = r.Get(ctx, client.ObjectKey{Name: policyName}, policy); err != nil {
		return nil, fmt.Errorf("failed to get ImageBuildPolicy %q: %w", policyName, err)
	}
	strategyName := strategyNameFor(policy, request.BuildFile.Mode)
	if err = r.ensureBuild(ctx, requestBuild, policy, strategyName); err != nil {
		return nil, fmt.Errorf("failed to ensure Build for rebuild request: %w", err)
	}
	counter := nextCounter(ib.Status.BuildRunCounter)
	desired := newBuildRun(ib, counter)
	desired.Name = fmt.Sprintf("%s-buildrun-rebuild-%d", ib.Name, counter)
	outputImage := request.Output.Image
	if request.Value != "" {
		var tagErr error
		outputImage, tagErr = imageWithTag(request.Output.Image, request.Value)
		if tagErr != nil {
			return nil, fmt.Errorf("failed to select rebuild output tag %q: %w", request.Value, tagErr)
		}
	}
	desired.Spec.Output = &shipwright.Image{Image: outputImage}
	br, _, err := r.getOrCreateBuildRun(ctx, ib, desired)
	if err != nil {
		return nil, err
	}
	orig := ib.DeepCopy()
	ib.Status.BuildRunCounter = counter
	ib.Status.LastBuildRunRef = br.Name
	ib.Status.PendingRebuildRequests = ib.Status.PendingRebuildRequests[1:]
	if err := r.Status().Patch(ctx, ib, client.MergeFrom(orig)); err != nil {
		return nil, fmt.Errorf("failed to update ImageBuild after rebuild request: %w", err)
	}
	return br, nil
}

func (r *Reconciler) patchOnPushTriggered(
	ctx context.Context, ib *buildv1alpha1.ImageBuild, br *shipwright.BuildRun,
	triggerCounter int64, event buildv1alpha1.ImageBuildOnPushEvent,
) error {
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &buildv1alpha1.ImageBuild{}
		key := types.NamespacedName{Name: ib.Name, Namespace: ib.Namespace}
		if err := r.Get(ctx, key, latest); err != nil {
			return fmt.Errorf("failed to refresh ImageBuild before recording trigger: %w", err)
		}
		if latest.Status.OnPush == nil || len(latest.Status.OnPush.Pending) == 0 ||
			latest.Status.OnPush.Pending[0].Ref != event.Ref || latest.Status.OnPush.Pending[0].CommitSHA != event.CommitSHA {
			return fmt.Errorf("%w: %q", errPendingPushChanged, br.Name)
		}
		metadataBefore := latest.DeepCopy()
		if err := r.recordBuildSpec(latest); err != nil {
			return fmt.Errorf("failed to record configured build inputs: %w", err)
		}
		if err := r.Patch(ctx, latest, client.MergeFrom(metadataBefore)); err != nil {
			return fmt.Errorf("failed to record configured build inputs: %w", err)
		}
		if err := r.Get(ctx, key, latest); err != nil {
			return fmt.Errorf("failed to refresh ImageBuild before recording trigger: %w", err)
		}
		if latest.Status.OnPush == nil || len(latest.Status.OnPush.Pending) == 0 ||
			latest.Status.OnPush.Pending[0].Ref != event.Ref || latest.Status.OnPush.Pending[0].CommitSHA != event.CommitSHA {
			return fmt.Errorf("%w: %q", errPendingPushChanged, br.Name)
		}
		orig := latest.DeepCopy()
		latest.Status.OnPush.TriggerCounter = triggerCounter
		latest.Status.OnPush.LastTriggeredBuildRun = &buildv1alpha1.ImageBuildOnPushLastTriggered{
			Name:        br.Name,
			Ref:         event.Ref,
			CommitSHA:   event.CommitSHA,
			TriggeredAt: metav1.Now(),
		}
		latest.Status.OnPush.Pending = latest.Status.OnPush.Pending[1:]
		latest.Status.BuildRunCounter = triggerCounter
		latest.Status.LastBuildRunRef = br.Name
		statusPatch := client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})
		if err := r.Status().Patch(ctx, latest, statusPatch); err != nil {
			return fmt.Errorf("failed to patch push-trigger triggered status: %w", err)
		}
		*ib = *latest
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to record push trigger: %w", err)
	}
	return nil
}

func (r *Reconciler) recordCompletedPush(
	ctx context.Context, ib *buildv1alpha1.ImageBuild, br *shipwright.BuildRun,
) error {
	if ib.Status.OnPush == nil || ib.Status.OnPush.LastTriggeredBuildRun == nil ||
		ib.Status.OnPush.LastTriggeredBuildRun.Name != br.Name || isActiveBuildRun(br) {
		return nil
	}
	triggered := ib.Status.OnPush.LastTriggeredBuildRun
	key := buildv1alpha1.ImageBuildOnPushEventKey{Ref: triggered.Ref, CommitSHA: triggered.CommitSHA}
	for _, completed := range ib.Status.OnPush.Completed {
		if completed == key {
			return nil
		}
	}
	orig := ib.DeepCopy()
	ib.Status.OnPush.Completed = append(ib.Status.OnPush.Completed, key)
	if len(ib.Status.OnPush.Completed) > buildv1alpha1.MaxCompletedOnPushEvents {
		firstRetained := len(ib.Status.OnPush.Completed) - buildv1alpha1.MaxCompletedOnPushEvents
		ib.Status.OnPush.Completed = ib.Status.OnPush.Completed[firstRetained:]
	}
	if err := r.Status().Patch(ctx, ib, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("failed to record completed push event: %w", err)
	}
	return nil
}

func outputImageForPush(configuredImage string, event buildv1alpha1.ImageBuildOnPushEvent) (string, error) {
	if strings.HasPrefix(event.Ref, "refs/tags/") {
		return imageWithTag(configuredImage, strings.TrimPrefix(event.Ref, "refs/tags/"))
	}
	return configuredImage, nil
}

func imageWithTag(image, tag string) (string, error) {
	if tag == "" || distref.TagRegexp.FindString(tag) != tag {
		return "", fmt.Errorf("%w: %q", errInvalidImageTag, tag)
	}
	named, err := distref.ParseNormalizedNamed(image)
	if err != nil {
		return "", fmt.Errorf("invalid output image %q: %w", image, err)
	}
	tagged, err := distref.WithTag(distref.TrimNamed(named), tag)
	if err != nil {
		return "", fmt.Errorf("failed to apply image tag: %w", err)
	}
	return tagged.String(), nil
}
