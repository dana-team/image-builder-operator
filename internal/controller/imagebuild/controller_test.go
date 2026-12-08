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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	webhookSecretName   = "wh-secret"
	webhookSecretKey    = "token"
	wrongSecretKey      = "wrong-key"
	tokenValue          = "my-token"
	revisionV2          = "v2.0.0"
	deletedBuildRunName = "deleted-br"
)

func TestReconcile(t *testing.T) {
	ctx := context.Background()

	t.Run("spec changes rebuild to the configured output tag", func(t *testing.T) {
		policy := newImageBuildPolicy()
		strategy := newClusterBuildStrategy(absentStrategyName)
		ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
		r, c := newReconciler(t, ib, policy, strategy)

		requireReconcile(t, ctx, r, ib)

		latest := requireImageBuild(t, ctx, c, ib)
		latest.Generation = 2
		latest.Spec.Source.Git.Revision = revisionV2
		require.NoError(t, c.Update(ctx, latest))
		requireReconcile(t, ctx, r, latest)

		buildRuns := &shipwright.BuildRunList{}
		require.NoError(t, c.List(ctx, buildRuns, client.InNamespace(ib.Namespace)))
		require.Len(t, buildRuns.Items, 2)
		build := &shipwright.Build{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Name: buildNameFor(ib), Namespace: ib.Namespace}, build))
		require.Equal(t, ib.Spec.Output.Image, build.Spec.Output.Image)
	})

	t.Run("release trigger builds its commit and output tag", func(t *testing.T) {
		policy := newImageBuildPolicy()
		strategy := newClusterBuildStrategy(absentStrategyName)
		ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
		ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
		ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
			Pending: []buildv1alpha1.ImageBuildOnPushEvent{{Ref: tagRef, CommitSHA: commitSHA}},
		}
		r, c := newReconciler(t, ib, policy, strategy)

		requireReconcile(t, ctx, r, ib)

		build := &shipwright.Build{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Name: buildNameFor(ib), Namespace: ib.Namespace}, build))
		require.Equal(t, commitSHA, *build.Spec.Source.Git.Revision)
		require.Equal(t, "registry.example.com/team/app:v1.2.3", build.Spec.Output.Image)

		buildRuns := &shipwright.BuildRunList{}
		require.NoError(t, c.List(ctx, buildRuns, client.InNamespace(ib.Namespace)))
		require.Len(t, buildRuns.Items, 1)
		require.Equal(t, "registry.example.com/team/app:v1.2.3", buildRuns.Items[0].Spec.Output.Image)
	})

	t.Run("dependency validation", func(t *testing.T) {
		t.Run("reports not ready when policy missing", func(t *testing.T) {
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			r, c := newReconciler(t, ib)

			res := requireReconcile(t, ctx, r, ib)
			require.Equal(t, errorRequeueInterval, res.RequeueAfter)

			latest := requireImageBuild(t, ctx, c, ib)
			requireCondition(t, latest.Status.Conditions, TypeReady, metav1.ConditionFalse, ReasonMissingPolicy)
		})

		t.Run("retries when strategy unavailable", func(t *testing.T) {
			policy := newImageBuildPolicy()
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			r, c := newReconciler(t, ib, policy)

			res := requireReconcile(t, ctx, r, ib)
			require.Equal(t, errorRequeueInterval, res.RequeueAfter)

			latest := requireImageBuild(t, ctx, c, ib)
			requireCondition(t, latest.Status.Conditions, TypeReady, metav1.ConditionFalse, ReasonBuildStrategyNotFound)
		})
	})

	t.Run("webhook validation", func(t *testing.T) {
		t.Run("reports not ready when secret missing", func(t *testing.T) {
			ib := newWebhookImageBuild(t)
			r, c := newReconciler(t, ib)

			res := requireReconcile(t, ctx, r, ib)
			require.Equal(t, errorRequeueInterval, res.RequeueAfter)

			latest := requireImageBuild(t, ctx, c, ib)
			requireCondition(t, latest.Status.Conditions, TypeReady, metav1.ConditionFalse, ReasonWebhookSecretMissing)
		})

		t.Run("reports not ready when secret missing required key", func(t *testing.T) {
			ib := newWebhookImageBuild(t)

			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      webhookSecretName,
					Namespace: ib.Namespace,
				},
				Data: map[string][]byte{
					wrongSecretKey: []byte(tokenValue),
				},
			}

			r, c := newReconciler(t, ib, secret)

			res := requireReconcile(t, ctx, r, ib)
			require.Equal(t, errorRequeueInterval, res.RequeueAfter)

			latest := requireImageBuild(t, ctx, c, ib)
			requireCondition(t, latest.Status.Conditions, TypeReady, metav1.ConditionFalse, ReasonWebhookSecretInvalidKey)
		})
	})

	t.Run("status tracking", func(t *testing.T) {
		t.Run("reflects spec changes across reconciliations", func(t *testing.T) {
			policy := newImageBuildPolicy()
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			ib.Generation = 1

			strategy := newClusterBuildStrategy(absentStrategyName)

			r, c := newReconciler(t, ib, policy, strategy)

			requireReconcile(t, ctx, r, ib)

			latest := requireImageBuild(t, ctx, c, ib)
			require.Equal(t, int64(1), latest.Status.ObservedGeneration)
			require.Equal(t, buildNameFor(ib), latest.Status.BuildRef)

			latest.Generation = 2
			latest.Spec.Source.Git.Revision = revisionV2
			require.NoError(t, c.Update(ctx, latest))

			requireReconcile(t, ctx, r, latest)

			latest = requireImageBuild(t, ctx, c, latest)
			require.Equal(t, int64(2), latest.Status.ObservedGeneration)
			require.Equal(t, buildNameFor(latest), latest.Status.BuildRef)

			readyCond := meta.FindStatusCondition(latest.Status.Conditions, TypeReady)
			require.NotNil(t, readyCond)
			require.Equal(t, int64(2), readyCond.ObservedGeneration)
		})
	})

	t.Run("failure scenarios", func(t *testing.T) {
		t.Run("no-ops when ImageBuild is deleted", func(t *testing.T) {
			r, _ := newReconciler(t)

			res, err := r.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: "ib-" + t.Name(), Namespace: "ns-" + t.Name()},
			})
			require.NoError(t, err)
			require.Equal(t, ctrl.Result{}, res)
		})

		t.Run("continues without error when no BuildRun is available", func(t *testing.T) {
			policy := newImageBuildPolicy()
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			ib.Status.LastBuildRunRef = deletedBuildRunName
			require.NoError(t, (&Reconciler{}).recordBuildSpec(ib))

			strategy := newClusterBuildStrategy(absentStrategyName)

			r, c := newReconciler(t, ib, policy, strategy)

			res := requireReconcile(t, ctx, r, ib)
			require.Equal(t, ctrl.Result{}, res)

			latest := requireImageBuild(t, ctx, c, ib)
			requireCondition(t, latest.Status.Conditions, TypeReady, metav1.ConditionTrue, ReasonReconciled)
		})

		t.Run("reports not ready when Build owned by another ImageBuild", func(t *testing.T) {
			policy := newImageBuildPolicy()
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			strategy := newClusterBuildStrategy(absentStrategyName)

			conflictingImageBuild := newConflictingImageBuild(ib.Namespace)
			conflictingBuild := &shipwright.Build{
				ObjectMeta: metav1.ObjectMeta{
					Name:      buildNameFor(ib),
					Namespace: ib.Namespace,
				},
			}
			require.NoError(t, controllerutil.SetControllerReference(conflictingImageBuild, conflictingBuild, newScheme(t)))

			r, c := newReconciler(t, ib, policy, strategy, conflictingBuild)

			res := requireReconcile(t, ctx, r, ib)
			require.Zero(t, res.RequeueAfter)

			latest := requireImageBuild(t, ctx, c, ib)
			requireCondition(t, latest.Status.Conditions, TypeReady, metav1.ConditionFalse, ReasonBuildConflict)
		})

		t.Run("reports not ready when BuildRun owned by another ImageBuild", func(t *testing.T) {
			policy := newImageBuildPolicy()
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			strategy := newClusterBuildStrategy(absentStrategyName)

			conflictingImageBuild := newConflictingImageBuild(ib.Namespace)
			conflictingBuildRun := newBuildRun(ib, nextCounter(ib.Status.BuildRunCounter))
			require.NoError(t, controllerutil.SetControllerReference(conflictingImageBuild, conflictingBuildRun, newScheme(t)))

			r, c := newReconciler(t, ib, policy, strategy, conflictingBuildRun)

			res := requireReconcile(t, ctx, r, ib)
			require.Zero(t, res.RequeueAfter)

			latest := requireImageBuild(t, ctx, c, ib)
			requireCondition(t, latest.Status.Conditions, TypeReady, metav1.ConditionFalse, ReasonBuildRunConflict)
		})

		t.Run("reports not ready when push-trigger rebuild fails", func(t *testing.T) {
			policy := newImageBuildPolicy()
			strategy := newClusterBuildStrategy(absentStrategyName)

			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
			ib.Spec.OnPush = &buildv1alpha1.ImageBuildOnPush{
				WebhookSecretRef: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: webhookSecretName},
					Key:                  webhookSecretKey,
				},
			}
			ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
				Pending: []buildv1alpha1.ImageBuildOnPushEvent{{CommitSHA: "abc123"}},
			}

			webhookSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      webhookSecretName,
					Namespace: ib.Namespace,
				},
				Data: map[string][]byte{
					webhookSecretKey: []byte(tokenValue),
				},
			}

			conflictingImageBuild := newConflictingImageBuild(ib.Namespace)
			conflictingBuildRun := &shipwright.BuildRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("%s-buildrun-onpush-%d", ib.Name, 1),
					Namespace: ib.Namespace,
				},
			}
			require.NoError(t, controllerutil.SetControllerReference(conflictingImageBuild, conflictingBuildRun, newScheme(t)))

			r, c := newReconciler(t, ib, policy, strategy, webhookSecret, conflictingBuildRun)

			res := requireReconcile(t, ctx, r, ib)
			require.Zero(t, res.RequeueAfter, "AlreadyOwnedError is permanent; no scheduled requeue")

			latest := requireImageBuild(t, ctx, c, ib)
			requireCondition(t, latest.Status.Conditions, TypeReady, metav1.ConditionFalse, ReasonBuildRunReconcileFailed)
		})
	})

	t.Run("build progression", func(t *testing.T) {
		t.Run("records built image after successful build", func(t *testing.T) {
			policy := newImageBuildPolicy()
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			strategy := newClusterBuildStrategy(absentStrategyName)

			successfulBuildRun := &shipwright.BuildRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "successful-br",
					Namespace: ib.Namespace,
				},
			}
			successfulBuildRun.Status.SetCondition(&shipwright.Condition{
				Type:   shipwright.Succeeded,
				Status: corev1.ConditionTrue,
			})
			successfulBuildRun.Status.Output = &shipwright.Output{Digest: "sha256:abc123"}
			require.NoError(t, controllerutil.SetControllerReference(ib, successfulBuildRun, newScheme(t)))

			ib.Status.LastBuildRunRef = successfulBuildRun.Name
			require.NoError(t, (&Reconciler{}).recordBuildSpec(ib))

			r, c := newReconciler(t, ib, policy, strategy, successfulBuildRun)

			res := requireReconcile(t, ctx, r, ib)
			require.Equal(t, ctrl.Result{}, res)

			latest := requireImageBuild(t, ctx, c, ib)
			require.Equal(t, ib.Spec.Output.Image+"@sha256:abc123", latest.Status.LatestImage)
		})

		t.Run("records trigger-selected BuildRun output after successful build", func(t *testing.T) {
			policy := newImageBuildPolicy()
			strategy := newClusterBuildStrategy(absentStrategyName)
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			ib.Status.LastBuildRunRef = "successful-br"
			successfulBuildRun := &shipwright.BuildRun{
				ObjectMeta: metav1.ObjectMeta{Name: ib.Status.LastBuildRunRef, Namespace: ib.Namespace},
				Spec:       shipwright.BuildRunSpec{Output: &shipwright.Image{Image: outputImageV123}},
			}
			successfulBuildRun.Status.SetCondition(&shipwright.Condition{Type: shipwright.Succeeded, Status: corev1.ConditionTrue})
			successfulBuildRun.Status.BuildSpec = &shipwright.BuildSpec{Output: shipwright.Image{Image: ib.Spec.Output.Image}}
			require.NoError(t, controllerutil.SetControllerReference(ib, successfulBuildRun, newScheme(t)))
			require.NoError(t, (&Reconciler{}).recordBuildSpec(ib))

			r, c := newReconciler(t, ib, policy, strategy, successfulBuildRun)
			requireReconcile(t, ctx, r, ib)

			latest := requireImageBuild(t, ctx, c, ib)
			require.Equal(t, outputImageV123, latest.Status.LatestImage)
		})

		t.Run("preserves last published image when trigger-selected build fails", func(t *testing.T) {
			policy := newImageBuildPolicy()
			strategy := newClusterBuildStrategy(absentStrategyName)
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			ib.Status.LastBuildRunRef = "failed-br"
			ib.Status.LatestImage = "registry.example.com/team/app:v1.2.2"
			failedBuildRun := &shipwright.BuildRun{
				ObjectMeta: metav1.ObjectMeta{Name: ib.Status.LastBuildRunRef, Namespace: ib.Namespace},
				Spec:       shipwright.BuildRunSpec{Output: &shipwright.Image{Image: outputImageV123}},
			}
			failedBuildRun.Status.SetCondition(&shipwright.Condition{Type: shipwright.Succeeded, Status: corev1.ConditionFalse})
			require.NoError(t, controllerutil.SetControllerReference(ib, failedBuildRun, newScheme(t)))

			r, c := newReconciler(t, ib, policy, strategy, failedBuildRun)
			requireReconcile(t, ctx, r, ib)

			latest := requireImageBuild(t, ctx, c, ib)
			require.Equal(t, "registry.example.com/team/app:v1.2.2", latest.Status.LatestImage)
		})

		t.Run("requeues while build is running", func(t *testing.T) {
			policy := newImageBuildPolicy()
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			strategy := newClusterBuildStrategy(absentStrategyName)

			runningBuildRun := &shipwright.BuildRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "running-br",
					Namespace: ib.Namespace,
				},
			}
			runningBuildRun.Status.SetCondition(&shipwright.Condition{
				Type:   shipwright.Succeeded,
				Status: corev1.ConditionUnknown,
			})
			require.NoError(t, controllerutil.SetControllerReference(ib, runningBuildRun, newScheme(t)))

			ib.Status.LastBuildRunRef = runningBuildRun.Name
			require.NoError(t, (&Reconciler{}).recordBuildSpec(ib))

			r, _ := newReconciler(t, ib, policy, strategy, runningBuildRun)

			res := requireReconcile(t, ctx, r, ib)
			require.Equal(t, buildRunPollInterval, res.RequeueAfter)
		})
	})

	t.Run("retry behavior", func(t *testing.T) {
		t.Run("retries after interval when build run creation fails", func(t *testing.T) {
			policy := newImageBuildPolicy()
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			strategy := newClusterBuildStrategy(absentStrategyName)

			r, c := newReconciler(t, ib, policy, strategy)
			r.Client = &getErrorClient{Client: c, err: errFake}

			res, err := r.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: ib.Name, Namespace: ib.Namespace},
			})
			require.NoError(t, err)
			require.Equal(t, errorRequeueInterval, res.RequeueAfter)

			latest := requireImageBuild(t, ctx, c, ib)
			requireCondition(t, latest.Status.Conditions, TypeReady, metav1.ConditionFalse, ReasonBuildRunReconcileFailed)
		})

		t.Run("delays rebuild when commit received recently", func(t *testing.T) {
			policy := newImageBuildPolicy()
			strategy := newClusterBuildStrategy(absentStrategyName)

			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush}
			ib.Spec.OnPush = &buildv1alpha1.ImageBuildOnPush{
				WebhookSecretRef: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: webhookSecretName},
					Key:                  webhookSecretKey,
				},
			}
			ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
				Pending: []buildv1alpha1.ImageBuildOnPushEvent{{
					CommitSHA:  commitSHA,
					ReceivedAt: metav1.NewTime(time.Now()),
				}},
			}

			webhookSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      webhookSecretName,
					Namespace: ib.Namespace,
				},
				Data: map[string][]byte{
					webhookSecretKey: []byte(tokenValue),
				},
			}

			r, _ := newReconciler(t, ib, policy, strategy, webhookSecret)

			res := requireReconcile(t, ctx, r, ib)
			require.NotZero(t, res.RequeueAfter)
			require.LessOrEqual(t, res.RequeueAfter, onPushDebounce)
		})
	})

	t.Run("error handling", func(t *testing.T) {
		t.Run("retries when prerequisite setup fails", func(t *testing.T) {
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())

			baseReconciler, baseClient := newReconciler(t, ib)
			r := &Reconciler{
				Client: &patchErrorClient{Client: baseClient, err: errFake},
				Scheme: baseReconciler.Scheme,
			}

			res, err := r.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: ib.Name, Namespace: ib.Namespace},
			})
			require.Error(t, err)
			require.Equal(t, errorRequeueInterval, res.RequeueAfter)
		})

		t.Run("requeues when status patch fails in build phase", func(t *testing.T) {
			policy := newImageBuildPolicy()
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			strategy := newClusterBuildStrategy(absentStrategyName)

			baseReconciler, baseClient := newReconciler(t, ib, policy, strategy)
			r := &Reconciler{
				Client: &statusPatchErrorClient{Client: baseClient, err: errFake},
				Scheme: baseReconciler.Scheme,
			}

			res, err := r.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: ib.Name, Namespace: ib.Namespace},
			})
			require.NoError(t, err)
			require.Equal(t, errorRequeueInterval, res.RequeueAfter)
		})

		t.Run("reports error on unexpected build run lookup failure", func(t *testing.T) {
			policy := newImageBuildPolicy()
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			ib.Status.LastBuildRunRef = "some-br"
			require.NoError(t, (&Reconciler{}).recordBuildSpec(ib))

			strategy := newClusterBuildStrategy(absentStrategyName)

			r, _ := newReconciler(t, ib, policy, strategy)
			r.Client = &getErrorClient{Client: r.Client, err: errFake}

			res, err := r.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: ib.Name, Namespace: ib.Namespace},
			})
			require.Error(t, err)
			require.Equal(t, ctrl.Result{}, res)
		})

		t.Run("reports error when status sync fails", func(t *testing.T) {
			policy := newImageBuildPolicy()
			ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
			ib.Status.BuildRef = buildNameFor(ib)
			ib.Status.ObservedGeneration = ib.Generation
			ib.Status.LastBuildRunRef = existingBuildRunName
			require.NoError(t, (&Reconciler{}).recordBuildSpec(ib))

			strategy := newClusterBuildStrategy(absentStrategyName)
			existingBuildRun := &shipwright.BuildRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      existingBuildRunName,
					Namespace: ib.Namespace,
				},
			}

			baseReconciler, baseClient := newReconciler(t, ib, policy, strategy, existingBuildRun)
			r := &Reconciler{
				Client: &statusPatchErrorClient{Client: baseClient, err: errFake},
				Scheme: baseReconciler.Scheme,
			}

			res, err := r.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: ib.Name, Namespace: ib.Namespace},
			})
			require.Error(t, err)
			require.Equal(t, ctrl.Result{}, res)
		})
	})
}

func TestReconcileStatus(t *testing.T) {
	ctx := context.Background()

	t.Run("sets ready on first successful reconcile", func(t *testing.T) {
		ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
		r, c := newReconciler(t, ib)

		poll, err := r.reconcileStatus(ctx, ib, nil)
		require.NoError(t, err)
		require.False(t, poll)

		latest := requireImageBuild(t, ctx, c, ib)
		requireCondition(t, latest.Status.Conditions, TypeReady, metav1.ConditionTrue, ReasonReconciled)
	})

	t.Run("skips polling when no build run exists", func(t *testing.T) {
		ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
		r, _ := newReconciler(t, ib)

		poll, err := r.reconcileStatus(ctx, ib, nil)
		require.NoError(t, err)
		require.False(t, poll)
	})
}

func TestReconcileBuildRun(t *testing.T) {
	ctx := context.Background()

	t.Run("surfaces unexpected errors without changing status", func(t *testing.T) {
		ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
		ib.Status.LastBuildRunRef = "some-br"
		require.NoError(t, (&Reconciler{}).recordBuildSpec(ib))

		r, c := newReconciler(t, ib)
		r.Client = &getErrorClient{Client: r.Client, err: errFake}

		br, requeue, err := r.reconcileBuildRun(ctx, ib)
		require.Nil(t, br)
		require.Nil(t, requeue)
		require.Error(t, err)
		require.NotErrorIs(t, err, errBuildRunFailed)

		latest := &buildv1alpha1.ImageBuild{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
		require.Empty(t, latest.Status.Conditions, "no condition should be patched for unexpected errors")
	})

}

func newWebhookImageBuild(t *testing.T) *buildv1alpha1.ImageBuild {
	t.Helper()

	ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
	ib.Spec.Rebuild = &buildv1alpha1.ImageBuildRebuild{
		Mode: buildv1alpha1.ImageBuildRebuildModeOnPush,
	}
	ib.Spec.OnPush = &buildv1alpha1.ImageBuildOnPush{
		WebhookSecretRef: corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: webhookSecretName},
			Key:                  webhookSecretKey,
		},
	}
	return ib
}

func requireReconcile(t *testing.T, ctx context.Context, r *Reconciler, ib *buildv1alpha1.ImageBuild) ctrl.Result {
	t.Helper()

	res, err := r.Reconcile(ctx, ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      ib.Name,
			Namespace: ib.Namespace,
		},
	})
	require.NoError(t, err)
	return res
}

func requireImageBuild(t *testing.T, ctx context.Context, c client.Client, ib *buildv1alpha1.ImageBuild) *buildv1alpha1.ImageBuild {
	t.Helper()

	latest := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), latest))
	return latest
}

func TestReconcileDefaultBuildRun(t *testing.T) {
	ctx := context.Background()

	t.Run("reuses last BuildRun when spec unchanged", func(t *testing.T) {
		ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
		ib.Status.LastBuildRunRef = existingBuildRunName

		lastBuildRun := &shipwright.BuildRun{
			ObjectMeta: metav1.ObjectMeta{
				Name:      existingBuildRunName,
				Namespace: ib.Namespace,
			},
		}

		r, _ := newReconciler(t, ib, lastBuildRun)
		require.NoError(t, r.recordBuildSpec(ib))

		br, err := r.reconcileDefaultBuildRun(ctx, ib)
		require.NoError(t, err)
		require.NotNil(t, br)
		require.Equal(t, lastBuildRun.Name, br.Name)
	})

	t.Run("tolerates deleted BuildRun gracefully", func(t *testing.T) {
		ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
		ib.Status.LastBuildRunRef = "deleted-br"

		r, _ := newReconciler(t, ib)
		require.NoError(t, r.recordBuildSpec(ib))

		br, err := r.reconcileDefaultBuildRun(ctx, ib)
		require.NoError(t, err)
		require.Nil(t, br)
	})
}

func TestReconcileBuild(t *testing.T) {
	ctx := context.Background()

	t.Run("selects present strategy when BuildFile mode is present", func(t *testing.T) {
		policy := newImageBuildPolicy()
		ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
		ib.Spec.BuildFile.Mode = buildv1alpha1.ImageBuildFileModePresent

		strategy := newClusterBuildStrategy(policy.Spec.ClusterBuildStrategy.BuildFile.Present)
		r, c := newReconciler(t, ib, policy, strategy)

		err := r.reconcileBuild(ctx, ib)
		require.NoError(t, err)

		build := &shipwright.Build{}
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: buildNameFor(ib), Namespace: ib.Namespace}, build))
		require.Equal(t, policy.Spec.ClusterBuildStrategy.BuildFile.Present, build.Spec.Strategy.Name)
	})

	t.Run("reports not ready on build reconciliation error", func(t *testing.T) {
		policy := newImageBuildPolicy()
		ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())
		strategy := newClusterBuildStrategy(absentStrategyName)

		s := newScheme(t)
		fc := fake.NewClientBuilder().
			WithScheme(s).
			WithStatusSubresource(&buildv1alpha1.ImageBuild{}).
			WithObjects(ib, policy, strategy).
			Build()

		r := &Reconciler{
			Client: &buildCreateErrorClient{Client: fc},
			Scheme: s,
		}

		err := r.reconcileBuild(ctx, ib)
		require.Error(t, err)

		latest := &buildv1alpha1.ImageBuild{}
		require.NoError(t, fc.Get(ctx, client.ObjectKeyFromObject(ib), latest))
		requireCondition(t, latest.Status.Conditions, TypeReady, metav1.ConditionFalse, ReasonBuildReconcileFailed)
	})
}
