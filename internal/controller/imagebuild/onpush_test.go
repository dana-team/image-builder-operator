package imagebuild

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	buildv1alpha1 "github.com/dana-team/image-builder-operator/api/v1alpha1"
	shipwright "github.com/shipwright-io/build/pkg/apis/build/v1beta1"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestCaptureRebuildTag(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: "v2"}
	r, c := newReconciler(t, ib)

	require.NoError(t, r.captureRebuildTag(ctx, ib))
	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.NoError(t, r.captureRebuildTag(ctx, latest))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Len(t, latest.Status.PendingRebuildRequests, 1)
	require.Equal(t, "v2", latest.Status.PendingRebuildRequests[0].OutputTag)
	require.NotContains(t, latest.Annotations, buildv1alpha1.AnnotationKeyRebuildRequest)
	require.Equal(t, latest.Status.PendingRebuildRequests[0].ID,
		latest.Status.AcceptedRebuildRequestID)
}

func TestCaptureRebuildTagRepeatedTag(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: "v2"}
	ib.Spec.Source.Git.Revision = "first"
	r, c := newReconciler(t, ib)

	require.NoError(t, r.captureRebuildTag(ctx, ib))
	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	latest.Spec.Source.Git.Revision = "second"
	latest.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest] = "v2"
	require.NoError(t, c.Update(ctx, latest))

	require.NoError(t, r.captureRebuildTag(ctx, latest))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Len(t, latest.Status.PendingRebuildRequests, 2)
	require.NotEqual(t, latest.Status.PendingRebuildRequests[0].ID, latest.Status.PendingRebuildRequests[1].ID)
	require.Equal(t, "first", latest.Status.PendingRebuildRequests[0].Source.Git.Revision)
	require.Equal(t, "second", latest.Status.PendingRebuildRequests[1].Source.Git.Revision)
	require.NotContains(t, latest.Annotations, buildv1alpha1.AnnotationKeyRebuildRequest)
}

func TestCaptureRebuildTagRetriesFailedAnnotationClear(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: "v2"}
	r, base := newReconciler(t, ib)
	c := &failAnnotationPatchOnceClient{Client: base}
	r.Client = c
	require.ErrorIs(t, r.captureRebuildTag(ctx, ib), errAnnotationPatch)

	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Len(t, latest.Status.PendingRebuildRequests, 1)

	require.NoError(t, r.captureRebuildTag(ctx, latest))
	require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Len(t, latest.Status.PendingRebuildRequests, 1)
	require.Equal(t, latest.Status.PendingRebuildRequests[0].ID,
		latest.Status.AcceptedRebuildRequestID)
	require.NotContains(t, latest.Annotations, buildv1alpha1.AnnotationKeyRebuildRequest)
}

func TestCaptureRebuildTagRetriesFailedAcceptance(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: "v2"}
	r, base := newReconciler(t, ib)
	r.Client = &failStatusPatchOnceClient{Client: base}

	require.ErrorIs(t, r.captureRebuildTag(ctx, ib), errStatusPatch)

	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Len(t, latest.Status.PendingRebuildRequests, 1)
	require.Empty(t, latest.Status.AcceptedRebuildRequestID)
	require.Equal(t, "v2", latest.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest])

	require.NoError(t, r.captureRebuildTag(ctx, latest))
	require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Len(t, latest.Status.PendingRebuildRequests, 1)
	require.Equal(t, latest.Status.PendingRebuildRequests[0].ID,
		latest.Status.AcceptedRebuildRequestID)
	require.NotContains(t, latest.Annotations, buildv1alpha1.AnnotationKeyRebuildRequest)
}

var errStatusPatch = errors.New("injected status patch failure")

type failStatusPatchOnceClient struct {
	client.Client
	failed bool
}

func (c *failStatusPatchOnceClient) Status() client.SubResourceWriter {
	return &failStatusPatchOnceWriter{SubResourceWriter: c.Client.Status(), client: c}
}

type failStatusPatchOnceWriter struct {
	client.SubResourceWriter
	client *failStatusPatchOnceClient
}

func (w *failStatusPatchOnceWriter) Patch(
	ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
) error {
	if ib, ok := obj.(*buildv1alpha1.ImageBuild); ok &&
		ib.Status.AcceptedRebuildRequestID != "" && !w.client.failed {
		w.client.failed = true
		return errStatusPatch
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

var errAnnotationPatch = errors.New("injected annotation patch failure")

type failAnnotationPatchOnceClient struct {
	client.Client
	failed bool
}

func (c *failAnnotationPatchOnceClient) Patch(
	ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption,
) error {
	if _, ok := obj.(*buildv1alpha1.ImageBuild); ok && !c.failed {
		c.failed = true
		return errAnnotationPatch
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func TestCaptureRebuildTagRejectsOnPushConfiguration(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
	ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: "v2"}
	r, c := newReconciler(t, ib)

	require.ErrorIs(t, r.captureRebuildTag(ctx, ib), errConflictingBuildTriggers)

	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Empty(t, latest.Status.PendingRebuildRequests)
	require.Equal(t, "v2", latest.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest])
}

func TestCaptureRebuildTagRejectsPendingProviderEvent(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: "v2"}
	ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
		Pending: &buildv1alpha1.ImageBuildOnPushEvent{Ref: mainBranchRef, CommitSHA: commitSHA},
	}
	r, c := newReconciler(t, ib)

	require.ErrorIs(t, r.captureRebuildTag(ctx, ib), errConflictingBuildTriggers)

	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Empty(t, latest.Status.PendingRebuildRequests)
	require.Equal(t, "v2", latest.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest])
}

func TestCaptureRebuildTagLeavesRequestWhenQueueIsFull(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: "release-101"}
	ib.Status.PendingRebuildRequests = make([]buildv1alpha1.ImageBuildRebuildRequest, buildv1alpha1.MaxImageBuildRequests)
	r, c := newReconciler(t, ib)

	require.ErrorIs(t, r.captureRebuildTag(ctx, ib), errRebuildQueueFull)

	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Len(t, latest.Status.PendingRebuildRequests, buildv1alpha1.MaxImageBuildRequests)
	require.Equal(t, "release-101", latest.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest])
}

func TestCaptureRebuildTagDoesNotClearConcurrentReplacement(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: "v2"}
	r, base := newReconciler(t, ib)
	c := &replaceAnnotationClient{Client: base, key: client.ObjectKeyFromObject(ib), replacement: "v3"}
	r.Client = c

	err := r.captureRebuildTag(ctx, ib)
	require.ErrorIs(t, err, errRebuildAnnotationChanged)

	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Equal(t, "v3", latest.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest])
	require.Len(t, latest.Status.PendingRebuildRequests, 1)
	require.Equal(t, "v2", latest.Status.PendingRebuildRequests[0].OutputTag)
}

type replaceAnnotationClient struct {
	client.Client
	key         client.ObjectKey
	replacement string
	patched     bool
}

func (c *replaceAnnotationClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key == c.key && c.patched {
		if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
			return err
		}
		ib := obj.(*buildv1alpha1.ImageBuild)
		ib.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest] = c.replacement
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *replaceAnnotationClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if ib, ok := obj.(*buildv1alpha1.ImageBuild); ok && len(ib.Status.PendingRebuildRequests) > 0 {
		if err := c.Client.Patch(ctx, obj, patch, opts...); err != nil {
			return err
		}
		current := &buildv1alpha1.ImageBuild{}
		if err := c.Client.Get(ctx, c.key, current); err != nil {
			return err
		}
		if current.Annotations == nil {
			current.Annotations = make(map[string]string)
		}
		current.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest] = c.replacement
		if err := c.Update(ctx, current); err != nil {
			return err
		}
		c.patched = true
		return nil
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func TestUncompletedBuildRequestCountExcludesCompletedLastRequest(t *testing.T) {
	ib := newImageBuild("ib", "ns")
	ib.Status.PendingRebuildRequests = make([]buildv1alpha1.ImageBuildRebuildRequest, buildv1alpha1.MaxImageBuildRequests)
	ib.Status.LastBuildRequestID = "active-or-most-recent"
	ib.Status.CompletedBuildRequestIDs = []string{"active-or-most-recent"}

	require.Equal(t, buildv1alpha1.MaxImageBuildRequests, uncompletedBuildRequestCount(ib))
	ib.Status.CompletedBuildRequestIDs = nil
	require.Equal(t, buildv1alpha1.MaxImageBuildRequests+1, uncompletedBuildRequestCount(ib))
}

func TestOnPushBuildRunUsesCommitSHAOutputTag(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Name = strings.Repeat("a", 63)
	ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
	ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
		Pending: &buildv1alpha1.ImageBuildOnPushEvent{
			Ref: mainBranchRef, CommitSHA: commitSHA, ReceivedAt: metav1.NewTime(time.Now().Add(-time.Minute)),
		},
	}
	r, c := newReconciler(t, ib, newImageBuildPolicy(), newClusterBuildStrategy(absentStrategyName))

	br, requeue, err := r.reconcileOnPushBuildRun(ctx, ib)
	require.NoError(t, err)
	require.Nil(t, requeue)
	require.NotNil(t, br)
	require.LessOrEqual(t, len(br.Name), 63)
	require.Equal(t, outputImageRepo+":abc123", br.Spec.Output.Image)
	build := &shipwright.Build{}
	require.NotNil(t, br.Spec.Build.Name)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: ib.Namespace, Name: *br.Spec.Build.Name}, build))
	require.Equal(t, commitSHA, *build.Spec.Source.Git.Revision)
	require.NotEqual(t, buildNameFor(ib), build.Name)
	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Nil(t, latest.Status.OnPush.Pending)
	require.Empty(t, latest.Status.PendingRebuildRequests)
	require.Equal(t, br.Name, latest.Status.OnPush.LastTriggeredBuildRun.Name)
}

func TestOnPushBuildRunRequeuesWhileAnotherBuildIsActive(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.UID = "ib-uid"
	ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
	ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
		Pending: &buildv1alpha1.ImageBuildOnPushEvent{
			Ref: mainBranchRef, CommitSHA: commitSHA, ReceivedAt: metav1.NewTime(time.Now().Add(-time.Minute)),
		},
	}
	active := newBuildRun(ib, 1)
	active.Name = "active-buildrun"
	ib.Status.LastBuildRunRef = active.Name
	r, c := newReconciler(t, ib, active, newImageBuildPolicy())
	require.NoError(t, controllerutil.SetControllerReference(ib, active, r.Scheme))
	require.NoError(t, c.Update(ctx, active))

	got, requeue, err := r.reconcileOnPushBuildRun(ctx, ib)

	require.NoError(t, err)
	require.Equal(t, active.Name, got.Name)
	require.NotNil(t, requeue)
	require.Equal(t, buildRunPollInterval, *requeue)
}

func TestOnPushBuildRunWaitsForQueuedRebuild(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
	ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
		Pending: &buildv1alpha1.ImageBuildOnPushEvent{
			Ref: mainBranchRef, CommitSHA: commitSHA, ReceivedAt: metav1.NewTime(time.Now().Add(-time.Minute)),
		},
	}
	ib.Status.PendingRebuildRequests = []buildv1alpha1.ImageBuildRebuildRequest{{ID: "queued", OutputTag: "v2"}}
	r, _ := newReconciler(t, ib, newImageBuildPolicy())

	br, _, err := r.reconcileOnPushBuildRun(ctx, ib)
	require.NoError(t, err)
	require.Nil(t, br)
	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.NotNil(t, latest.Status.OnPush.Pending)
}

func TestSelectBuildRunDrainsQueuedRebuildBeforePendingPush(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.UID = "queued-owner"
	ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
	ib.Status.PendingRebuildRequests = []buildv1alpha1.ImageBuildRebuildRequest{{
		ID: rebuildRequestID, OutputTag: releaseTag, Output: ib.Spec.Output,
		Source: ib.Spec.Source, BuildFile: ib.Spec.BuildFile,
	}}
	ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
		Pending: &buildv1alpha1.ImageBuildOnPushEvent{
			Ref: mainBranchRef, CommitSHA: commitSHA, ReceivedAt: metav1.NewTime(time.Now().Add(-time.Minute)),
		},
	}
	r, c := newReconciler(t, ib, newImageBuildPolicy(), newClusterBuildStrategy(absentStrategyName))

	br, _, err := r.selectBuildRun(ctx, ib)
	if err != nil || br == nil {
		t.Fatalf("selectBuildRun with queued rebuild: got %v, error %v", br, err)
	}
	if br.Spec.Output.Image != outputImageRepo+":"+releaseTag || ib.Status.OnPush.Pending == nil {
		t.Fatalf("queued rebuild output = %q, pending push = %v", br.Spec.Output.Image, ib.Status.OnPush.Pending)
	}
	br.Status.SetCondition(&shipwright.Condition{Type: shipwright.Succeeded, Status: corev1.ConditionFalse})
	if err = c.Update(ctx, br); err != nil {
		t.Fatal(err)
	}
	if err = c.Get(ctx, client.ObjectKeyFromObject(ib), ib); err != nil {
		t.Fatal(err)
	}
	push, _, err := r.selectBuildRun(ctx, ib)
	if err != nil || push == nil {
		t.Fatalf("selectBuildRun after queued rebuild: got %v, error %v", push, err)
	}
	if push.Spec.Output.Image != outputImageRepo+":"+commitSHA || ib.Status.OnPush.Pending != nil {
		t.Errorf("push output = %q, pending push = %v", push.Spec.Output.Image, ib.Status.OnPush.Pending)
	}
}

func TestRebuildRequestCreatesBuildRun(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild(strings.Repeat("a", 63), "ns")
	ib.Spec.Source.Git.Revision = "main"
	ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: releaseTag}
	policy := newImageBuildPolicy()
	strategy := newClusterBuildStrategy(absentStrategyName)
	r, c := newReconciler(t, ib, policy, strategy)
	require.NoError(t, r.captureRebuildTag(ctx, ib))
	queued := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), queued))

	br, err := r.reconcileRebuildRequest(ctx, queued)
	require.NoError(t, err)
	require.NotNil(t, br)
	require.Equal(t, outputImageRepo+":release-1", br.Spec.Output.Image)
	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Empty(t, latest.Status.AcceptedRebuildRequestID)
	require.NotEqual(t, buildNameFor(ib), *br.Spec.Build.Name)
	require.LessOrEqual(t, len(br.Name), 63)
	build := &shipwright.Build{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: ib.Namespace, Name: *br.Spec.Build.Name}, build))
	require.LessOrEqual(t, len(build.Name), 63)
	require.Equal(t, ib.Spec.Source.Git.Revision, *build.Spec.Source.Git.Revision)
}

func TestRebuildRequestWaitsForActiveBuildRun(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.UID = "ib-uid"
	ib.Status.LastBuildRunRef = "active-buildrun"
	ib.Status.PendingRebuildRequests = []buildv1alpha1.ImageBuildRebuildRequest{{
		ID: rebuildRequestID, OutputTag: releaseTag, Output: ib.Spec.Output,
		Source: ib.Spec.Source, BuildFile: ib.Spec.BuildFile,
	}}
	active := newBuildRun(ib, 1)
	active.Name = ib.Status.LastBuildRunRef
	r, c := newReconciler(t, ib, active)
	require.NoError(t, controllerutil.SetControllerReference(ib, active, r.Scheme))
	require.NoError(t, c.Update(ctx, active))

	br, err := r.reconcileRebuildRequest(ctx, ib)

	require.NoError(t, err)
	require.Equal(t, active.Name, br.Name)
	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Len(t, latest.Status.PendingRebuildRequests, 1)
	buildRuns := &shipwright.BuildRunList{}
	require.NoError(t, c.List(ctx, buildRuns, client.InNamespace(ib.Namespace)))
	require.Len(t, buildRuns.Items, 1)
}

func TestRecordCompletedBuildRequest(t *testing.T) {
	for _, tc := range []struct {
		name            string
		succeeded       bool
		wantLatestImage string
	}{
		{name: "successful build records selected output", succeeded: true, wantLatestImage: outputImageV123},
		{name: "failed build preserves published image", wantLatestImage: publishedImage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ib := newImageBuild("ib", "ns")
			ib.Status.LastBuildRunRef = "request-buildrun"
			ib.Status.LastBuildRequestID = rebuildRequestID
			ib.Status.LatestImage = publishedImage
			br := &shipwright.BuildRun{
				ObjectMeta: metav1.ObjectMeta{Name: ib.Status.LastBuildRunRef, Namespace: ib.Namespace},
				Spec: shipwright.BuildRunSpec{
					Build:  shipwright.ReferencedBuild{Name: ptr.To(uniqueBuildName(ib.Name, "rebuild", rebuildRequestID, 1, 57) + "-build")},
					Output: &shipwright.Image{Image: outputImageV123},
				},
			}
			status := corev1.ConditionFalse
			if tc.succeeded {
				status = corev1.ConditionTrue
			}
			br.Status.SetCondition(&shipwright.Condition{Type: shipwright.Succeeded, Status: status})
			br.Labels = map[string]string{buildv1alpha1.LabelKeyParentImageBuild: ib.Name}
			require.NoError(t, controllerutil.SetControllerReference(ib, br, newScheme(t)))
			build := &shipwright.Build{ObjectMeta: metav1.ObjectMeta{
				Name: br.Spec.BuildName(), Namespace: ib.Namespace,
			}}
			require.NoError(t, controllerutil.SetControllerReference(ib, build, newScheme(t)))
			r, c := newReconciler(t, ib, br, build)

			require.NoError(t, r.recordCompletedBuildRequest(ctx, ib))
			latest := &buildv1alpha1.ImageBuild{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
			require.Equal(t, tc.wantLatestImage, latest.Status.LatestImage)
			require.Equal(t, []string{rebuildRequestID}, latest.Status.CompletedBuildRequestIDs)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(build), &shipwright.Build{}))

			// Reconciliation may revisit the same terminal BuildRun; completion stays unique.
			require.NoError(t, r.recordCompletedBuildRequest(ctx, latest))
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
			require.Equal(t, []string{rebuildRequestID}, latest.Status.CompletedBuildRequestIDs)
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(build), &shipwright.Build{}))

			// Retention removes the owned Build after completion is recorded.
			require.NoError(t, r.reconcileBuildRunRetention(ctx, latest))
			require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(build), &shipwright.Build{})))
		})
	}
}

func TestRecordCompletedBuildRequestWhenBuildRunIsMissing(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Status.LastBuildRunRef = "deleted-request-buildrun"
	ib.Status.LastBuildRequestID = rebuildRequestID
	r, c := newReconciler(t, ib)

	require.NoError(t, r.recordCompletedBuildRequest(ctx, ib))
	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Equal(t, []string{rebuildRequestID}, latest.Status.CompletedBuildRequestIDs)
	require.False(t, hasUncompletedRebuildRequest(latest))

	// Reconciliation may revisit the missing BuildRun after recording completion.
	require.NoError(t, r.recordCompletedBuildRequest(ctx, latest))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Equal(t, []string{rebuildRequestID}, latest.Status.CompletedBuildRequestIDs)
}

func TestRebuildBuildRunNameIsBounded(t *testing.T) {
	name := rebuildBuildRunName(strings.Repeat("a", 63), "request-id", 1)
	require.LessOrEqual(t, len(name), 63)
	require.True(t, strings.HasPrefix(name, strings.Repeat("a", 32)))
	require.Contains(t, name, "-rebuild-1-")
}

func TestIsActiveBuildRun(t *testing.T) {
	for _, tc := range []struct {
		name      string
		condition corev1.ConditionStatus
		want      bool
	}{
		{name: "no status", want: true},
		{name: "succeeded", condition: corev1.ConditionTrue, want: false},
		{name: "failed", condition: corev1.ConditionFalse, want: false},
		{name: "running", condition: corev1.ConditionUnknown, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			br := &shipwright.BuildRun{}
			if tc.condition != "" {
				br.Status.Conditions = append(br.Status.Conditions, shipwright.Condition{
					Type: shipwright.Succeeded, Status: tc.condition,
				})
			}
			require.Equal(t, tc.want, isActiveBuildRun(br))
		})
	}
}
