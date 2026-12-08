package imagebuild

import (
	"context"
	"fmt"
	"testing"
	"time"

	buildv1alpha1 "github.com/dana-team/image-builder-operator/api/v1alpha1"
	shipwright "github.com/shipwright-io/build/pkg/apis/build/v1beta1"
	"github.com/stretchr/testify/require"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	commitSHA          = "abc123"
	differentCommitSHA = "xyz789"
)

func TestReconcileOnPushBuildRun(t *testing.T) {
	ctx := context.Background()
	imageBuildName := "ib"
	imageBuildNamespace := "ns"
	refName := "refs/heads/main"
	expectedOnPushBuildRunName := fmt.Sprintf("%s-buildrun-onpush-1", imageBuildName)
	failedBuildRunName := "failed-br"

	t.Run("creates BuildRun with onpush naming", func(t *testing.T) {
		ib := newImageBuild(imageBuildName, imageBuildNamespace)
		ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
		ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
			Pending: []buildv1alpha1.ImageBuildOnPushEvent{{Ref: refName, CommitSHA: commitSHA}},
		}

		policy := newImageBuildPolicy()
		r, _ := newReconciler(t, policy, ib)

		br, requeue, err := r.reconcileOnPushBuildRun(ctx, ib)
		require.NoError(t, err)
		require.Nil(t, requeue)
		require.NotNil(t, br)
		require.Equal(t, expectedOnPushBuildRunName, br.Name)
		require.Equal(t, string(buildv1alpha1.ImageBuildRebuildModeOnPush), br.Labels[buildv1alpha1.LabelKeyRebuildMode])
	})

	t.Run("tag push uses event commit and tag while branch push uses configured tag", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			ref       string
			wantImage string
		}{
			{name: "branch", ref: refName, wantImage: outputImageRepo + ":latest"},
			{name: "tag", ref: tagRef, wantImage: outputImageRepo + ":v1.2.3"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ib := newImageBuild(imageBuildName, imageBuildNamespace)
				ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
				ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
					Pending: []buildv1alpha1.ImageBuildOnPushEvent{{Ref: tc.ref, CommitSHA: commitSHA}},
				}
				policy := newImageBuildPolicy()
				strategy := newClusterBuildStrategy(absentStrategyName)
				r, c := newReconciler(t, policy, strategy, ib)
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ib)})
				require.NoError(t, err)
				build := &shipwright.Build{}
				require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: ib.Namespace, Name: buildNameFor(ib)}, build))
				require.Equal(t, commitSHA, *build.Spec.Source.Git.Revision)
				require.Equal(t, tc.wantImage, build.Spec.Output.Image)
				latest := &buildv1alpha1.ImageBuild{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
				require.Equal(t, outputImageRepo+":latest", latest.Spec.Output.Image)
			})
		}
	})

	t.Run("returns active BuildRun when present", func(t *testing.T) {
		ib := newImageBuild(imageBuildName, imageBuildNamespace)
		ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
		activeBuildRunName := "active-br"
		ib.Status.LastBuildRunRef = activeBuildRunName
		ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
			Pending: []buildv1alpha1.ImageBuildOnPushEvent{{Ref: refName, CommitSHA: commitSHA}},
		}

		activeBuildRun := &shipwright.BuildRun{
			ObjectMeta: metav1.ObjectMeta{Name: activeBuildRunName, Namespace: ib.Namespace},
		}
		require.NoError(t, controllerutil.SetControllerReference(ib, activeBuildRun, newScheme(t)))

		policy := newImageBuildPolicy()
		r, _ := newReconciler(t, policy, ib, activeBuildRun)

		br, requeue, err := r.reconcileOnPushBuildRun(ctx, ib)
		require.NoError(t, err)
		require.Nil(t, requeue)
		require.NotNil(t, br, "should return the active BuildRun for status mapping")
		require.Equal(t, activeBuildRun.Name, br.Name)
	})

	t.Run("clears pending when commit already triggered", func(t *testing.T) {
		ib := newImageBuild(imageBuildName, imageBuildNamespace)
		ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
		ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
			Pending: []buildv1alpha1.ImageBuildOnPushEvent{{Ref: refName, CommitSHA: commitSHA}},
			LastTriggeredBuildRun: &buildv1alpha1.ImageBuildOnPushLastTriggered{
				Name:      expectedOnPushBuildRunName,
				Ref:       refName,
				CommitSHA: commitSHA,
			},
		}

		policy := newImageBuildPolicy()
		r, c := newReconciler(t, policy, ib)

		br, requeue, err := r.reconcileOnPushBuildRun(ctx, ib)
		require.NoError(t, err)
		require.Nil(t, requeue)
		require.Nil(t, br)
		require.Empty(t, ib.Status.OnPush.Pending)

		latest := &buildv1alpha1.ImageBuild{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
		require.NotNil(t, latest.Status.OnPush)
		require.Empty(t, latest.Status.OnPush.Pending)
	})

	t.Run("requeues for debounce when event recently received", func(t *testing.T) {
		now := time.Now()
		ib := newImageBuild(imageBuildName, imageBuildNamespace)
		ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
		ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
			Pending: []buildv1alpha1.ImageBuildOnPushEvent{{
				Ref:        refName,
				CommitSHA:  commitSHA,
				ReceivedAt: metav1.NewTime(now),
			}},
		}

		policy := newImageBuildPolicy()
		r, _ := newReconciler(t, policy, ib)

		br, requeue, err := r.reconcileOnPushBuildRun(ctx, ib)
		require.NoError(t, err)
		require.NotNil(t, requeue, "should requeue for debounce")
		require.Nil(t, br)
		require.Positive(t, *requeue)
	})

	t.Run("requeues for push-trigger min interval", func(t *testing.T) {
		now := time.Now()
		ib := newImageBuild(imageBuildName, imageBuildNamespace)
		ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
		ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
			Pending: []buildv1alpha1.ImageBuildOnPushEvent{{Ref: refName, CommitSHA: commitSHA}},
			LastTriggeredBuildRun: &buildv1alpha1.ImageBuildOnPushLastTriggered{
				Name:        expectedOnPushBuildRunName,
				CommitSHA:   commitSHA,
				TriggeredAt: metav1.NewTime(now),
			},
		}

		policy := newImageBuildPolicy()
		r, _ := newReconciler(t, policy, ib)

		br, requeue, err := r.reconcileOnPushBuildRun(ctx, ib)
		require.NoError(t, err)
		require.NotNil(t, requeue)
		require.Nil(t, br)
		require.Positive(t, *requeue)
	})

	t.Run("creates new BuildRun when last BuildRun succeeded", func(t *testing.T) {
		ib := newImageBuild(imageBuildName, imageBuildNamespace)
		doneBuildRunName := "done-br"
		ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
		ib.Status.LastBuildRunRef = doneBuildRunName
		ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
			Pending: []buildv1alpha1.ImageBuildOnPushEvent{{Ref: refName, CommitSHA: commitSHA}},
		}

		doneBuildRun := &shipwright.BuildRun{
			ObjectMeta: metav1.ObjectMeta{Name: doneBuildRunName, Namespace: ib.Namespace},
		}
		require.NoError(t, controllerutil.SetControllerReference(ib, doneBuildRun, newScheme(t)))
		doneBuildRun.Status.Conditions = append(doneBuildRun.Status.Conditions, shipwright.Condition{
			Type:   shipwright.Succeeded,
			Status: corev1.ConditionTrue,
		})

		policy := newImageBuildPolicy()
		r, _ := newReconciler(t, policy, ib, doneBuildRun)

		br, requeue, err := r.reconcileOnPushBuildRun(ctx, ib)
		require.NoError(t, err)
		require.Nil(t, requeue)
		require.NotNil(t, br)
		require.Equal(t, fmt.Sprintf("%s-buildrun-onpush-1", ib.Name), br.Name)
	})

	t.Run("creates new BuildRun when last BuildRun failed", func(t *testing.T) {
		ib := newImageBuild(imageBuildName, imageBuildNamespace)
		ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
		ib.Status.LastBuildRunRef = failedBuildRunName
		ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
			Pending: []buildv1alpha1.ImageBuildOnPushEvent{{Ref: refName, CommitSHA: commitSHA}},
		}

		failedBuildRun := &shipwright.BuildRun{
			ObjectMeta: metav1.ObjectMeta{Name: failedBuildRunName, Namespace: ib.Namespace},
		}
		require.NoError(t, controllerutil.SetControllerReference(ib, failedBuildRun, newScheme(t)))
		failedBuildRun.Status.Conditions = append(failedBuildRun.Status.Conditions, shipwright.Condition{
			Type:   shipwright.Succeeded,
			Status: corev1.ConditionFalse,
		})

		policy := newImageBuildPolicy()
		r, _ := newReconciler(t, policy, ib, failedBuildRun)

		br, requeue, err := r.reconcileOnPushBuildRun(ctx, ib)
		require.NoError(t, err)
		require.Nil(t, requeue)
		require.NotNil(t, br)
		require.Equal(t, fmt.Sprintf("%s-buildrun-onpush-1", ib.Name), br.Name)
	})

	t.Run("returns error when last BuildRun fetch fails", func(t *testing.T) {
		ib := newImageBuild(imageBuildName, imageBuildNamespace)
		ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
		ib.Status.LastBuildRunRef = "missing-br"
		ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
			Pending: []buildv1alpha1.ImageBuildOnPushEvent{{Ref: refName, CommitSHA: commitSHA}},
		}

		policy := newImageBuildPolicy()
		r, _ := newReconciler(t, policy, ib)
		r.Client = &getErrorClient{Client: r.Client, err: errFake}

		br, requeue, err := r.reconcileOnPushBuildRun(ctx, ib)
		require.Error(t, err)
		require.Nil(t, requeue)
		require.Nil(t, br)
	})

	t.Run("returns conflict when BuildRun owned by another ImageBuild", func(t *testing.T) {
		ib := newImageBuild(imageBuildName, imageBuildNamespace)
		ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
		ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
			Pending: []buildv1alpha1.ImageBuildOnPushEvent{{Ref: refName, CommitSHA: commitSHA}},
		}
		counter := int64(1)

		conflict := newBuildRun(ib, 0)
		conflict.Name = fmt.Sprintf("%s-buildrun-onpush-%d", ib.Name, counter)

		conflictingImageBuild := newConflictingImageBuild(ib.Namespace)
		require.NoError(t, controllerutil.SetControllerReference(conflictingImageBuild, conflict, newScheme(t)))

		r, _ := newReconciler(t, ib, conflict)
		br, requeue, err := r.reconcileOnPushBuildRun(ctx, ib)
		require.Nil(t, br)
		require.Nil(t, requeue)
		require.Error(t, err)

		var alreadyOwned *controllerutil.AlreadyOwnedError
		require.ErrorAs(t, err, &alreadyOwned, "Should return AlreadyOwnedError when BuildRun has different owner")
	})
}

func TestRebuildRequestIsCapturedOnce(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: revisionV2}
	r, c := newReconciler(t, ib)

	require.NoError(t, r.captureRebuildRequest(ctx, ib))
	require.NoError(t, r.captureRebuildRequest(ctx, ib))
	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	require.Equal(t, []buildv1alpha1.ImageBuildRebuildRequest{{Value: revisionV2, Source: ib.Spec.Source, BuildFile: ib.Spec.BuildFile, Output: ib.Spec.Output}}, latest.Status.PendingRebuildRequests)
	require.NotContains(t, latest.Annotations, buildv1alpha1.AnnotationKeyRebuildRequest)
}

func TestRebuildRequestCreatesBuildRunWithCapturedInputs(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		value     string
		wantImage string
	}{
		{name: "requested tag", value: revisionV2, wantImage: outputImageRepo + ":" + revisionV2},
		{name: "configured tag when omitted", value: "", wantImage: outputImageRepo + ":latest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ib := newImageBuild("ib", "ns")
			ib.Spec.Source.Git.Revision = "requested-revision"
			ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: tc.value}
			policy := newImageBuildPolicy()
			strategy := newClusterBuildStrategy(absentStrategyName)
			r, c := newReconciler(t, ib, policy, strategy)
			require.NoError(t, r.captureRebuildRequest(ctx, ib))
			br, err := r.reconcileRebuildRequest(ctx, ib)
			require.NoError(t, err)
			require.NotNil(t, br)
			build := &shipwright.Build{}
			require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: ib.Namespace, Name: buildNameFor(ib)}, build))
			require.Equal(t, "requested-revision", *build.Spec.Source.Git.Revision)
			require.Equal(t, tc.wantImage, br.Spec.Output.Image)
			second, err := r.reconcileRebuildRequest(ctx, ib)
			require.NoError(t, err)
			require.Nil(t, second)
			buildRuns := &shipwright.BuildRunList{}
			require.NoError(t, c.List(ctx, buildRuns, client.InNamespace(ib.Namespace)))
			require.Len(t, buildRuns.Items, 1)
		})
	}
}

func TestRebuildRequestsQueueDuringActiveBuild(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Spec.Source.Git.Revision = "revision-one"
	ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: "v1.0.0"}
	ib.Status.LastBuildRunRef = "active-buildrun"
	active := &shipwright.BuildRun{
		ObjectMeta: metav1.ObjectMeta{Name: ib.Status.LastBuildRunRef, Namespace: ib.Namespace},
	}
	require.NoError(t, controllerutil.SetControllerReference(ib, active, newScheme(t)))
	policy := newImageBuildPolicy()
	strategy := newClusterBuildStrategy(absentStrategyName)
	r, c := newReconciler(t, ib, active, policy, strategy)
	require.NoError(t, r.captureRebuildRequest(ctx, ib))

	queued := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), queued))
	queued.Spec.Source.Git.Revision = "revision-two"
	queued.Annotations = map[string]string{}
	queued.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest] = "v2.0.0"
	require.NoError(t, c.Update(ctx, queued))
	require.NoError(t, r.captureRebuildRequest(ctx, queued))
	queued = &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), queued))

	current, err := r.reconcileRebuildRequest(ctx, queued)
	require.NoError(t, err)
	require.Equal(t, active.Name, current.Name)
	require.Len(t, queued.Status.PendingRebuildRequests, 2)

	active.Status.Conditions = append(active.Status.Conditions, shipwright.Condition{
		Type: shipwright.Succeeded, Status: corev1.ConditionTrue,
	})
	require.NoError(t, c.Update(ctx, active))

	queued = &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), queued))
	first, err := r.reconcileRebuildRequest(ctx, queued)
	require.NoError(t, err)
	require.Equal(t, outputImageRepo+":v1.0.0", first.Spec.Output.Image)
	build := &shipwright.Build{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: ib.Namespace, Name: buildNameFor(ib)}, build))
	require.Equal(t, "revision-one", *build.Spec.Source.Git.Revision)

	first.Status.Conditions = append(first.Status.Conditions, shipwright.Condition{
		Type: shipwright.Succeeded, Status: corev1.ConditionTrue,
	})
	require.NoError(t, c.Update(ctx, first))
	queued = &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), queued))
	second, err := r.reconcileRebuildRequest(ctx, queued)
	require.NoError(t, err)
	require.Equal(t, outputImageRepo+":v2.0.0", second.Spec.Output.Image)
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: ib.Namespace, Name: buildNameFor(ib)}, build))
	require.Equal(t, "revision-two", *build.Spec.Source.Git.Revision)
}

func TestRebuildRequestRejectsInvalidTag(t *testing.T) {
	ib := newImageBuild("ib", "ns")
	ib.Annotations = map[string]string{buildv1alpha1.AnnotationKeyRebuildRequest: "bad/tag"}
	r, c := newReconciler(t, ib)
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ib)})
	require.NoError(t, err)
	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(ib), latest))
	require.Empty(t, latest.Status.PendingRebuildRequests)
	require.Equal(t, "bad/tag", latest.Annotations[buildv1alpha1.AnnotationKeyRebuildRequest])
	requireCondition(t, latest.Status.Conditions, TypeReady, metav1.ConditionFalse, ReasonInvalidRebuildRequest)
	buildRuns := &shipwright.BuildRunList{}
	require.NoError(t, c.List(context.Background(), buildRuns, client.InNamespace(ib.Namespace)))
	require.Empty(t, buildRuns.Items)
}

func TestIsRebuildEnabled(t *testing.T) {
	tests := []struct {
		name     string
		ib       *buildv1alpha1.ImageBuild
		expected bool
	}{
		{
			name:     "disabled when rebuild not configured",
			ib:       &buildv1alpha1.ImageBuild{},
			expected: false,
		},
		{
			name: "disabled when mode is not onpush",
			ib: &buildv1alpha1.ImageBuild{
				Spec: buildv1alpha1.ImageBuildSpec{
					Rebuild: &buildv1alpha1.ImageBuildRebuild{Mode: "manual"},
				},
			},
			expected: false,
		},
		{
			name: "disabled when no commit is pending",
			ib: &buildv1alpha1.ImageBuild{
				Spec: buildv1alpha1.ImageBuildSpec{
					Rebuild: &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush},
				},
				Status: buildv1alpha1.ImageBuildStatus{
					OnPush: &buildv1alpha1.ImageBuildOnPushStatus{},
				},
			},
			expected: false,
		},
		{
			name: "enabled when onpush mode set and commit pending",
			ib: &buildv1alpha1.ImageBuild{
				Spec: buildv1alpha1.ImageBuildSpec{
					Rebuild: &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush},
				},
				Status: buildv1alpha1.ImageBuildStatus{
					OnPush: &buildv1alpha1.ImageBuildOnPushStatus{
						Pending: []buildv1alpha1.ImageBuildOnPushEvent{{CommitSHA: commitSHA}},
					},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, isRebuildEnabled(tt.ib))
		})
	}
}

func TestRecordCompletedPushKeepsLatestHundredKeys(t *testing.T) {
	ib := newImageBuild("ib", "ns")
	ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
		LastTriggeredBuildRun: &buildv1alpha1.ImageBuildOnPushLastTriggered{
			Name: "finished", Ref: "refs/tags/v101.0.0", CommitSHA: "commit-101",
		},
		Completed: make([]buildv1alpha1.ImageBuildOnPushEventKey, buildv1alpha1.MaxCompletedOnPushEvents),
	}
	for i := range ib.Status.OnPush.Completed {
		ib.Status.OnPush.Completed[i] = buildv1alpha1.ImageBuildOnPushEventKey{Ref: "refs/tags/old", CommitSHA: fmt.Sprintf("commit-%d", i)}
	}
	br := &shipwright.BuildRun{ObjectMeta: metav1.ObjectMeta{Name: "finished", Namespace: ib.Namespace}}
	br.Status.Conditions = append(br.Status.Conditions, shipwright.Condition{Type: shipwright.Succeeded, Status: corev1.ConditionTrue})
	r, c := newReconciler(t, ib, br)
	require.NoError(t, r.recordCompletedPush(context.Background(), ib, br))
	updated := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(ib), updated))
	require.Len(t, updated.Status.OnPush.Completed, buildv1alpha1.MaxCompletedOnPushEvents)
	require.Equal(t, "commit-1", updated.Status.OnPush.Completed[0].CommitSHA)
	require.Equal(t, "commit-101", updated.Status.OnPush.Completed[len(updated.Status.OnPush.Completed)-1].CommitSHA)
}

func TestIsActiveBuildRun(t *testing.T) {
	tests := []struct {
		name           string
		conditionSetup func(br *shipwright.BuildRun)
		expected       bool
	}{
		{
			name:           "active when build run has no status yet",
			conditionSetup: nil,
			expected:       true,
		},
		{
			name: "inactive after build run succeeds",
			conditionSetup: func(br *shipwright.BuildRun) {
				br.Status.Conditions = append(br.Status.Conditions, shipwright.Condition{Type: shipwright.Succeeded, Status: corev1.ConditionTrue})
			},
			expected: false,
		},
		{
			name: "inactive after build run fails",
			conditionSetup: func(br *shipwright.BuildRun) {
				br.Status.Conditions = append(br.Status.Conditions, shipwright.Condition{Type: shipwright.Succeeded, Status: corev1.ConditionFalse})
			},
			expected: false,
		},
		{
			name: "active while build run is in progress",
			conditionSetup: func(br *shipwright.BuildRun) {
				br.Status.Conditions = append(br.Status.Conditions, shipwright.Condition{Type: shipwright.Succeeded, Status: corev1.ConditionUnknown})
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			br := &shipwright.BuildRun{}
			if tt.conditionSetup != nil {
				tt.conditionSetup(br)
			}
			require.Equal(t, tt.expected, isActiveBuildRun(br))
		})
	}
}

func TestEnsureOnPushLabel(t *testing.T) {
	ctx := context.Background()
	imageBuildName := "ib"
	imageBuildNamespace := "ns"

	t.Run("sets label when push-trigger rebuild enabled", func(t *testing.T) {
		ib := newImageBuild(imageBuildName, imageBuildNamespace)
		ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}

		r, c := newReconciler(t, ib)

		require.NoError(t, r.ensureOnPushLabel(ctx, ib))
		require.NotNil(t, ib.Labels)
		require.Equal(t, "true", ib.Labels[buildv1alpha1.LabelKeyOnPushEnabled])

		latest := &buildv1alpha1.ImageBuild{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
		require.NotNil(t, latest.Labels)
		require.Equal(t, "true", latest.Labels[buildv1alpha1.LabelKeyOnPushEnabled])
	})

	t.Run("clears label when push-trigger rebuild disabled", func(t *testing.T) {
		ib := newImageBuild(imageBuildName, imageBuildNamespace)
		ib.Labels = map[string]string{buildv1alpha1.LabelKeyOnPushEnabled: "true"}

		r, c := newReconciler(t, ib)

		require.NoError(t, r.ensureOnPushLabel(ctx, ib))
		require.NotNil(t, ib.Labels)
		require.Equal(t, "false", ib.Labels[buildv1alpha1.LabelKeyOnPushEnabled])

		latest := &buildv1alpha1.ImageBuild{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
		require.NotNil(t, latest.Labels)
		require.Equal(t, "false", latest.Labels[buildv1alpha1.LabelKeyOnPushEnabled])
	})
}
