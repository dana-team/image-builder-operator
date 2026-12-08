// Package imagebuild implements the ImageBuild controller.
package imagebuild

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	buildv1alpha1 "github.com/dana-team/image-builder-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	shipwright "github.com/shipwright-io/build/pkg/apis/build/v1beta1"
)

const (
	controllerName = "ImageBuildController"
	policyName     = "image-build-policy"

	buildRunPollInterval = 10 * time.Second
	errorRequeueInterval = 30 * time.Second
)

var (
	errWebhookSecretMissing    = errors.New("webhook secret not found")
	errWebhookSecretInvalidKey = errors.New("webhook secret key not found")
	errBuildRunFailed          = errors.New("buildrun reconciliation failed")
	errInvalidRebuildRequest   = errors.New("invalid rebuild request")
	errInvalidOutputImage      = errors.New("invalid output image")
	errInvalidImageTag         = errors.New("invalid container image tag")
	errPendingPushChanged      = errors.New("pending push event changed before BuildRun was recorded")
)

// Reconciler reconciles ImageBuild resources.
type Reconciler struct {
	client.Client
	Scheme        *runtime.Scheme
	EventRecorder events.EventRecorder
}

// +kubebuilder:rbac:groups=build.dana.io,resources=imagebuilds,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=build.dana.io,resources=imagebuilds/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=build.dana.io,resources=imagebuilds/finalizers,verbs=update
// +kubebuilder:rbac:groups=build.dana.io,resources=imagebuildpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=get;list;watch;create;patch;update
// +kubebuilder:rbac:groups="events.k8s.io",resources=events,verbs=get;list;watch;create;patch;update
// +kubebuilder:rbac:groups=shipwright.io,resources=builds,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=shipwright.io,resources=clusterbuildstrategies,verbs=get;list;watch
// +kubebuilder:rbac:groups=shipwright.io,resources=buildruns,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// SetupWithManager registers the controller and its watches with the given manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := ctrl.NewControllerManagedBy(mgr).
		For(&buildv1alpha1.ImageBuild{}).
		Owns(&shipwright.Build{}).
		Owns(&shipwright.BuildRun{}).
		Named(controllerName).
		Complete(r); err != nil {
		return fmt.Errorf("failed to build controller: %w", err)
	}

	return nil
}

// Reconcile reconciles the desired state of an ImageBuild with the cluster state.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("ImageBuildName", req.Name, "ImageBuildNamespace", req.Namespace)
	logger.Info("Starting Reconcile")

	imageBuild := &buildv1alpha1.ImageBuild{}
	if err := r.Get(ctx, req.NamespacedName, imageBuild); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get ImageBuild: %w", err)
	}
	if err := validateOutputImage(imageBuild.Spec.Output.Image); err != nil {
		r.setNotReady(ctx, imageBuild, ReasonInvalidOutputImage, err.Error())
		return ctrl.Result{}, nil
	}
	if imageBuild.Spec.Rebuild != nil && imageBuild.Spec.Rebuild.Mode == buildv1alpha1.ImageBuildRebuildModeOnPush &&
		imageBuild.Status.OnPush != nil && len(imageBuild.Status.OnPush.Pending) > 0 {
		if _, err := outputImageForPush(imageBuild.Spec.Output.Image, imageBuild.Status.OnPush.Pending[0]); err != nil {
			r.setNotReady(ctx, imageBuild, ReasonInvalidOutputImage, err.Error())
			return ctrl.Result{}, nil
		}
	}

	if err := r.ensureOnPushLabel(ctx, imageBuild); err != nil {
		return ctrl.Result{RequeueAfter: errorRequeueInterval}, err
	}
	if err := r.captureRebuildRequest(ctx, imageBuild); err != nil {
		if errors.Is(err, errInvalidRebuildRequest) {
			r.setNotReady(ctx, imageBuild, ReasonInvalidRebuildRequest, err.Error())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: errorRequeueInterval}, err
	}
	if err := r.validateWebhookSecret(ctx, imageBuild); err != nil {
		if errors.Is(err, errWebhookSecretMissing) || errors.Is(err, errWebhookSecretInvalidKey) {
			return ctrl.Result{RequeueAfter: errorRequeueInterval}, nil
		}
		return ctrl.Result{RequeueAfter: errorRequeueInterval}, err
	}

	if err := r.reconcileBuild(ctx, imageBuild); err != nil {
		var alreadyOwned *controllerutil.AlreadyOwnedError
		if errors.As(err, &alreadyOwned) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: errorRequeueInterval}, nil
	}

	buildRun, requeueAfter, err := r.reconcileBuildRun(ctx, imageBuild)
	if err != nil {
		if !errors.Is(err, errBuildRunFailed) {
			return ctrl.Result{}, err
		}
		requeue := errorRequeueInterval
		var alreadyOwned *controllerutil.AlreadyOwnedError
		if errors.As(err, &alreadyOwned) {
			requeue = 0
		}
		return ctrl.Result{RequeueAfter: requeue}, nil
	}
	if requeueAfter != nil {
		return ctrl.Result{RequeueAfter: *requeueAfter}, nil
	}

	poll, err := r.reconcileStatus(ctx, imageBuild, buildRun)
	if err != nil {
		return ctrl.Result{}, err
	}
	if poll {
		return ctrl.Result{RequeueAfter: buildRunPollInterval}, nil
	}

	return ctrl.Result{}, nil
}

func (r *Reconciler) reconcileStatus(
	ctx context.Context,
	imageBuild *buildv1alpha1.ImageBuild,
	buildRun *shipwright.BuildRun,
) (bool, error) {
	if buildRun != nil {
		if err := r.recordCompletedPush(ctx, imageBuild, buildRun); err != nil {
			return false, err
		}
		if err := r.patchBuildSucceededCondition(ctx, imageBuild, buildRun); err != nil {
			return false, err
		}
	}

	ready := meta.FindStatusCondition(imageBuild.Status.Conditions, TypeReady)
	if ready == nil ||
		ready.Status != metav1.ConditionTrue ||
		ready.ObservedGeneration != imageBuild.Generation ||
		ready.Reason != ReasonReconciled {
		if err := r.patchReadyCondition(
			ctx, imageBuild, metav1.ConditionTrue,
			ReasonReconciled, "ImageBuild is reconciled",
		); err != nil {
			return false, err
		}
	}

	if buildRun != nil && buildRun.IsSuccessful() {
		if err := r.patchLatestImage(ctx, imageBuild, computeLatestImage(imageBuild, buildRun)); err != nil {
			return false, err
		}
	}

	cond := meta.FindStatusCondition(imageBuild.Status.Conditions, TypeBuildSucceeded)
	if cond != nil && cond.Status == metav1.ConditionUnknown {
		return true, nil
	}

	return false, nil
}

// reconcileBuild reconciles the Build for the given ImageBuild
// based on the cluster-wide ImageBuildPolicy.
func (r *Reconciler) reconcileBuild(ctx context.Context, imageBuild *buildv1alpha1.ImageBuild) error {
	logger := log.FromContext(ctx)

	policy := &buildv1alpha1.ImageBuildPolicy{}
	if err := r.Get(ctx, client.ObjectKey{Name: policyName}, policy); err != nil {
		if apierrors.IsNotFound(err) {
			r.setNotReady(ctx, imageBuild, ReasonMissingPolicy, "ImageBuildPolicy is missing")
		}
		return fmt.Errorf("failed to get ImageBuildPolicy: %w", err)
	}

	selectedStrategyName := strategyNameFor(policy, imageBuild.Spec.BuildFile.Mode)

	if err := r.ensureBuild(ctx, imageBuild, policy, selectedStrategyName); err != nil {
		var (
			reason       = ReasonBuildReconcileFailed
			alreadyOwned *controllerutil.AlreadyOwnedError
		)

		switch {
		case apierrors.IsNotFound(err):
			reason = ReasonBuildStrategyNotFound
		case errors.As(err, &alreadyOwned):
			reason = ReasonBuildConflict
		}

		r.setNotReady(ctx, imageBuild, reason, err.Error())

		return err
	}

	if err := r.patchBuildRef(ctx, imageBuild); err != nil {
		logger.Error(err, "failed to patch BuildRef status")
		return err
	}

	return nil
}

// reconcileDefaultBuildRun creates a new BuildRun when the spec has changed,
// or returns the existing one otherwise.
func (r *Reconciler) reconcileDefaultBuildRun(
	ctx context.Context,
	imageBuild *buildv1alpha1.ImageBuild,
) (*shipwright.BuildRun, error) {
	if r.isSpecDrifted(ctx, imageBuild) {
		br, err := r.ensureBuildRun(ctx, imageBuild)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errBuildRunFailed, err)
		}

		if err := r.recordBuildSpec(imageBuild); err != nil {
			return nil, fmt.Errorf("failed to record build spec: %w", err)
		}
		if err := r.Update(ctx, imageBuild); err != nil {
			return nil, fmt.Errorf("failed to update ImageBuild: %w", err)
		}

		return br, nil
	}

	return r.getLastBuildRun(ctx, imageBuild)
}

// reconcileBuildRun reconciles the active or required BuildRun for the given ImageBuild.
// It tries push-trigger rebuild first, then falls back to spec-change BuildRun creation.
// On failure it patches the Ready condition with the appropriate reason.
func (r *Reconciler) reconcileBuildRun(
	ctx context.Context,
	ib *buildv1alpha1.ImageBuild,
) (*shipwright.BuildRun, *time.Duration, error) {
	if br, err := r.reconcileRebuildRequest(ctx, ib); err != nil || br != nil {
		return br, nil, err
	}
	if buildRun, requeueAfter, err := r.reconcileOnPushBuildRun(ctx, ib); err != nil {
		r.setNotReady(ctx, ib, ReasonBuildRunReconcileFailed, err.Error())
		return nil, nil, fmt.Errorf("%w: %w", errBuildRunFailed, err)
	} else if requeueAfter != nil || buildRun != nil {
		return buildRun, requeueAfter, nil
	}
	buildRun, err := r.reconcileDefaultBuildRun(ctx, ib)
	if err != nil {
		if !errors.Is(err, errBuildRunFailed) {
			return nil, nil, err
		}
		reason := ReasonBuildRunReconcileFailed
		var alreadyOwned *controllerutil.AlreadyOwnedError
		if errors.As(err, &alreadyOwned) {
			reason = ReasonBuildRunConflict
		}
		r.setNotReady(ctx, ib, reason, err.Error())
		return nil, nil, err
	}

	return buildRun, nil, nil
}

func (r *Reconciler) validateWebhookSecret(ctx context.Context, ib *buildv1alpha1.ImageBuild) error {
	if ib.Spec.OnPush == nil {
		return nil
	}

	secretName := ib.Spec.OnPush.WebhookSecretRef.Name
	secretKey := ib.Spec.OnPush.WebhookSecretRef.Key

	secret := &corev1.Secret{}
	key := client.ObjectKey{
		Namespace: ib.Namespace,
		Name:      secretName,
	}

	if err := r.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			r.setNotReady(ctx, ib, ReasonWebhookSecretMissing, fmt.Sprintf("WebhookSecret %q not found", secretName))
			return fmt.Errorf("%w: %q", errWebhookSecretMissing, secretName)
		}
		return fmt.Errorf("failed to get webhook secret %q: %w", secretName, err)
	}

	if _, ok := secret.Data[secretKey]; !ok {
		r.setNotReady(ctx, ib, ReasonWebhookSecretInvalidKey,
			fmt.Sprintf("WebhookSecret %q missing key %q", secretName, secretKey))
		return fmt.Errorf("%w: key %q in secret %q", errWebhookSecretInvalidKey, secretKey, secretName)
	}

	return nil
}
