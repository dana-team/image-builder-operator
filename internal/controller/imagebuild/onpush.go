package imagebuild

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	buildv1alpha1 "github.com/dana-team/image-builder-operator/api/v1alpha1"
	distref "github.com/distribution/reference"
	shipwright "github.com/shipwright-io/build/pkg/apis/build/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	onPushDebounce                  = 10 * time.Second
	onPushMinInterval               = 30 * time.Second
	clearedRebuildRequestAnnotation = "build.dana.io/cleared-rebuild-request-id"
)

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

func isDuplicatePushEvent(ib *buildv1alpha1.ImageBuild, event buildv1alpha1.ImageBuildOnPushEvent) bool {
	last := ib.Status.OnPush.LastTriggeredBuildRun
	return last != nil && last.CommitSHA == event.CommitSHA
}

func (r *Reconciler) clearDisabledOnPushEvent(ctx context.Context, ib *buildv1alpha1.ImageBuild) error {
	if ib.Spec.Rebuild != nil && ib.Spec.Rebuild.Mode == buildv1alpha1.ImageBuildRebuildModeOnPush ||
		ib.Status.OnPush == nil || ib.Status.OnPush.Pending == nil {
		return nil
	}

	orig := ib.DeepCopy()
	ib.Status.OnPush.Pending = nil
	if err := r.Status().Patch(ctx, ib, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("failed to clear pending push while on-push rebuild is disabled: %w", err)
	}
	return nil
}

func (r *Reconciler) reconcileOnPushBuildRun(
	ctx context.Context, ib *buildv1alpha1.ImageBuild,
) (*shipwright.BuildRun, *time.Duration, error) {
	if ib.Spec.Rebuild == nil || ib.Spec.Rebuild.Mode != buildv1alpha1.ImageBuildRebuildModeOnPush ||
		ib.Status.OnPush == nil || ib.Status.OnPush.Pending == nil {
		return nil, nil, nil
	}
	event := ib.Status.OnPush.Pending
	if remaining := remainingOnPushWait(ib, event); remaining != nil {
		return nil, remaining, nil
	}
	if isDuplicatePushEvent(ib, *event) {
		orig := ib.DeepCopy()
		ib.Status.OnPush.Pending = nil
		if err := r.Status().Patch(ctx, ib, client.MergeFrom(orig)); err != nil {
			return nil, nil, fmt.Errorf("failed to clear duplicate pending push: %w", err)
		}
		return nil, nil, nil
	}
	if hasUncompletedRebuildRequest(ib) {
		remaining := buildRunPollInterval
		return nil, &remaining, nil
	}
	active, err := r.getActiveBuildRun(ctx, ib)
	if err != nil {
		return nil, nil, err
	}
	if active != nil {
		remaining := buildRunPollInterval
		return active, &remaining, nil
	}
	counter := nextCounter(ib.Status.BuildRunCounter)
	pushBuild := ib.DeepCopy()
	pushBuild.Name = uniqueBuildName(ib.Name, "onpush", event.CommitSHA, counter, 57)
	pushBuild.Spec.Source.Git.Revision = event.CommitSHA
	policy := &buildv1alpha1.ImageBuildPolicy{}
	if err = r.Get(ctx, client.ObjectKey{Name: policyName}, policy); err != nil {
		return nil, nil, fmt.Errorf("failed to get ImageBuildPolicy %q: %w", policyName, err)
	}
	strategyName := strategyNameFor(policy, pushBuild.Spec.BuildFile.Mode)
	if err = r.ensureBuildWithOwner(ctx, ib, pushBuild, policy, strategyName); err != nil {
		return nil, nil, fmt.Errorf("failed to ensure push Build: %w", err)
	}
	desired := newBuildRun(ib, counter)
	desired.Name = uniqueBuildName(ib.Name, "onpush", event.CommitSHA, counter, 63)
	desired.Spec.Build.Name = ptr.To(buildNameFor(pushBuild))
	outputImage, err := imageWithTag(ib.Spec.Output.Image, event.CommitSHA)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to select push output tag %q: %w", event.CommitSHA, err)
	}
	desired.Spec.Output = &shipwright.Image{Image: outputImage}
	br, err := r.getOrCreateBuildRun(ctx, ib, desired)
	if err != nil {
		return nil, nil, err
	}
	orig := ib.DeepCopy()
	ib.Status.BuildRunCounter = counter
	ib.Status.LastBuildRunRef = br.Name
	ib.Status.OnPush.LastTriggeredBuildRun = &buildv1alpha1.ImageBuildOnPushLastTriggered{
		Name: br.Name, CommitSHA: event.CommitSHA, TriggeredAt: metav1.Now(),
	}
	ib.Status.OnPush.Pending = nil
	if err := r.Status().Patch(ctx, ib, client.MergeFrom(orig)); err != nil {
		return nil, nil, fmt.Errorf("failed to record triggered push BuildRun: %w", err)
	}
	return br, nil, nil
}

func remainingOnPushWait(ib *buildv1alpha1.ImageBuild, event *buildv1alpha1.ImageBuildOnPushEvent) *time.Duration {
	if !event.ReceivedAt.IsZero() {
		if remaining := time.Until(event.ReceivedAt.Add(onPushDebounce)); remaining > 0 {
			return &remaining
		}
	}
	if last := ib.Status.OnPush.LastTriggeredBuildRun; last != nil && !last.TriggeredAt.IsZero() {
		if remaining := time.Until(last.TriggeredAt.Add(onPushMinInterval)); remaining > 0 {
			return &remaining
		}
	}
	return nil
}

func (r *Reconciler) captureRebuildTag(ctx context.Context, ib *buildv1alpha1.ImageBuild) error {
	tag, exists := ib.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest]
	if !exists {
		return nil
	}
	if ib.Spec.Rebuild != nil && ib.Spec.Rebuild.Mode == buildv1alpha1.ImageBuildRebuildModeOnPush {
		return errConflictingBuildTriggers
	}
	if ib.Status.OnPush != nil && ib.Status.OnPush.Pending != nil {
		return errConflictingBuildTriggers
	}
	if tag == "" || distref.TagRegexp.FindString(tag) != tag {
		return fmt.Errorf("%w: invalid requested output tag %q", errInvalidRebuildRequest, tag)
	}
	if request := pendingRequestForAnnotation(ib, tag); request != nil {
		return r.clearAndAcceptRebuildTag(ctx, ib, tag, request.ID)
	}
	if uncompletedBuildRequestCount(ib) >= buildv1alpha1.MaxImageBuildRequests {
		return fmt.Errorf("%w: request queue is full", errRebuildQueueFull)
	}

	request := buildv1alpha1.ImageBuildRebuildRequest{
		ID:         string(uuid.NewUUID()),
		OutputTag:  tag,
		ReceivedAt: metav1.Now(),
		Source:     ib.Spec.Source,
		BuildFile:  ib.Spec.BuildFile,
		Output:     ib.Spec.Output,
	}
	orig := ib.DeepCopy()
	ib.Status.PendingRebuildRequests = append(ib.Status.PendingRebuildRequests, request)
	if err := r.Status().Patch(ctx, ib, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("failed to record rebuild tag: %w", err)
	}
	return r.clearAndAcceptRebuildTag(ctx, ib, tag, request.ID)
}

func (r *Reconciler) clearAndAcceptRebuildTag(
	ctx context.Context, ib *buildv1alpha1.ImageBuild, tag, requestID string,
) error {
	current := &buildv1alpha1.ImageBuild{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(ib), current); err != nil {
		return fmt.Errorf("failed to refresh ImageBuild before accepting rebuild request: %w", err)
	}
	orig := current.DeepCopy()
	current.Status.AcceptedRebuildRequestID = requestID
	if err := r.Status().Patch(ctx, current, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("failed to record accepted rebuild request: %w", err)
	}
	return r.clearRebuildTagAnnotation(ctx, ib, tag, requestID)
}

func pendingRequestForAnnotation(ib *buildv1alpha1.ImageBuild, tag string) *buildv1alpha1.ImageBuildRebuildRequest {
	acceptedID := ib.Status.AcceptedRebuildRequestID
	acceptedIndex := -1
	requestIndex := -1
	for i := len(ib.Status.PendingRebuildRequests) - 1; i >= 0; i-- {
		request := &ib.Status.PendingRebuildRequests[i]
		if acceptedID != "" && request.ID == acceptedID {
			acceptedIndex = i
		}
		if requestIndex < 0 && request.OutputTag == tag {
			requestIndex = i
		}
	}
	if requestIndex < 0 ||
		ib.Status.PendingRebuildRequests[requestIndex].ID == ib.Annotations[clearedRebuildRequestAnnotation] ||
		(acceptedIndex >= 0 && requestIndex <= acceptedIndex &&
			ib.Status.PendingRebuildRequests[requestIndex].ID != acceptedID) {
		return nil
	}
	return &ib.Status.PendingRebuildRequests[requestIndex]
}

func uncompletedBuildRequestCount(ib *buildv1alpha1.ImageBuild) int {
	count := len(ib.Status.PendingRebuildRequests)
	if ib.Status.LastBuildRequestID == "" {
		return count
	}
	for _, id := range ib.Status.CompletedBuildRequestIDs {
		if id == ib.Status.LastBuildRequestID {
			return count
		}
	}
	return count + 1
}

func (r *Reconciler) clearRebuildTagAnnotation(
	ctx context.Context,
	ib *buildv1alpha1.ImageBuild,
	tag string,
	requestID string,
) error {
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		current := &buildv1alpha1.ImageBuild{}
		reader := r.APIReader
		if reader == nil {
			reader = r.Client
		}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(ib), current); err != nil {
			return fmt.Errorf("failed to refresh ImageBuild before clearing rebuild tag: %w", err)
		}
		if current.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest] != tag {
			return fmt.Errorf("%w before it could be cleared", errRebuildAnnotationChanged)
		}
		orig := current.DeepCopy()
		delete(current.Annotations, buildv1alpha1.AnnotationKeyRebuildRequest)
		if requestID != "" {
			// Record clearance atomically so a later request with the same tag is distinct.
			current.Annotations[clearedRebuildRequestAnnotation] = requestID
		}
		if current.Annotations == nil {
			current.Annotations = make(map[string]string)
		}
		patch := client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})
		if err := r.Patch(ctx, current, patch); err != nil {
			return fmt.Errorf("failed to clear rebuild tag annotation: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to clear accepted rebuild tag: %w", err)
	}
	latest := &buildv1alpha1.ImageBuild{}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(ib), latest); err != nil {
		return fmt.Errorf("failed to verify cleared rebuild tag: %w", err)
	}
	if _, stillPresent := latest.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest]; stillPresent {
		return fmt.Errorf("%w before it could be cleared", errRebuildAnnotationChanged)
	}
	return nil
}

func (r *Reconciler) reconcileRebuildRequest(
	ctx context.Context, ib *buildv1alpha1.ImageBuild,
) (*shipwright.BuildRun, error) {
	if err := r.recordCompletedBuildRequest(ctx, ib); err != nil {
		return nil, err
	}
	if len(ib.Status.PendingRebuildRequests) == 0 {
		return nil, nil
	}
	active, err := r.getActiveBuildRun(ctx, ib)
	if err != nil || active != nil {
		return active, err
	}
	request := ib.Status.PendingRebuildRequests[0]
	counter := nextCounter(ib.Status.BuildRunCounter)
	requestBuild := ib.DeepCopy()
	requestBuild.Name = uniqueBuildName(ib.Name, "rebuild", request.ID, counter, 57)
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
	desired := newBuildRun(ib, counter)
	desired.Name = rebuildBuildRunName(ib.Name, request.ID, counter)
	outputImage := request.Output.Image
	if request.OutputTag != "" {
		var tagErr error
		outputImage, tagErr = imageWithTag(request.Output.Image, request.OutputTag)
		if tagErr != nil {
			return nil, fmt.Errorf("failed to select rebuild output tag %q: %w", request.OutputTag, tagErr)
		}
	}
	if err = r.ensureBuildWithOwner(ctx, ib, requestBuild, policy, strategyName); err != nil {
		return nil, fmt.Errorf("failed to ensure request Build: %w", err)
	}
	desired.Spec.Build.Name = ptr.To(buildNameFor(requestBuild))
	desired.Spec.Output = &shipwright.Image{Image: outputImage}
	br, err := r.getOrCreateBuildRun(ctx, ib, desired)
	if err != nil {
		return nil, err
	}
	orig := ib.DeepCopy()
	ib.Status.BuildRunCounter = counter
	ib.Status.LastBuildRunRef = br.Name
	ib.Status.LastBuildRequestID = request.ID
	ib.Status.PendingRebuildRequests = ib.Status.PendingRebuildRequests[1:]
	if ib.Status.AcceptedRebuildRequestID == request.ID {
		ib.Status.AcceptedRebuildRequestID = ""
	}
	if err := r.Status().Patch(ctx, ib, client.MergeFrom(orig)); err != nil {
		return nil, fmt.Errorf("failed to update ImageBuild after rebuild request: %w", err)
	}
	return br, nil
}

func hasUncompletedRebuildRequest(ib *buildv1alpha1.ImageBuild) bool {
	return len(ib.Status.PendingRebuildRequests) > 0 ||
		(ib.Status.LastBuildRequestID != "" &&
			!containsString(ib.Status.CompletedBuildRequestIDs, ib.Status.LastBuildRequestID))
}

func rebuildBuildRunName(imageBuildName, requestID string, counter int64) string {
	return uniqueBuildName(imageBuildName, "rebuild", requestID, counter, 63)
}

func uniqueBuildName(imageBuildName, purpose, identity string, counter int64, maxLength int) string {
	requestHash := sha256.Sum256([]byte(identity))
	suffix := fmt.Sprintf("-%s-%d-%x", purpose, counter, requestHash[:6])
	maxPrefixLength := maxLength - len(suffix)
	prefix := strings.Trim(imageBuildName, "-")
	if len(prefix) > maxPrefixLength {
		prefix = prefix[:maxPrefixLength]
	}
	return prefix + suffix
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (r *Reconciler) recordCompletedBuildRequest(
	ctx context.Context, ib *buildv1alpha1.ImageBuild,
) error {
	if ib.Status.LastBuildRequestID == "" {
		return nil
	}
	br, err := r.getLastBuildRun(ctx, ib)
	if err != nil || (br != nil && isActiveBuildRun(br)) {
		return err
	}
	if br != nil && br.IsSuccessful() {
		if err := r.patchLatestImage(ctx, ib, computeLatestImage(ib, br)); err != nil {
			return fmt.Errorf("record latest image before completing rebuild request: %w", err)
		}
	}
	for _, id := range ib.Status.CompletedBuildRequestIDs {
		if id == ib.Status.LastBuildRequestID {
			return nil
		}
	}
	orig := ib.DeepCopy()
	ib.Status.CompletedBuildRequestIDs = append(ib.Status.CompletedBuildRequestIDs, ib.Status.LastBuildRequestID)
	if len(ib.Status.CompletedBuildRequestIDs) > buildv1alpha1.MaxImageBuildRequests {
		firstRetained := len(ib.Status.CompletedBuildRequestIDs) - buildv1alpha1.MaxImageBuildRequests
		ib.Status.CompletedBuildRequestIDs = ib.Status.CompletedBuildRequestIDs[firstRetained:]
	}
	if err := r.Status().Patch(ctx, ib, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("failed to record completed build request: %w", err)
	}
	return nil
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
