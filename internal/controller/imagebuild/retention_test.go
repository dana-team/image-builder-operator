package imagebuild

import (
	"context"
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
)

func TestHasRetentionParams(t *testing.T) {
	t.Run("reports false when retention is nil", func(t *testing.T) {
		require.False(t, hasRetentionParams(nil))
	})

	t.Run("reports false when no fields are set", func(t *testing.T) {
		require.False(t, hasRetentionParams(&buildv1alpha1.Retention{}))
	})

	t.Run("reports true when a field is set", func(t *testing.T) {
		cases := []struct {
			name string
			r    *buildv1alpha1.Retention
		}{
			{"failedLimit", &buildv1alpha1.Retention{FailedLimit: ptr.To(int32(1))}},
			{"succeededLimit", &buildv1alpha1.Retention{SucceededLimit: ptr.To(int32(2))}},
			{"ttlAfterFailed", &buildv1alpha1.Retention{TTLAfterFailed: &metav1.Duration{Duration: time.Minute}}},
			{"ttlAfterSucceeded", &buildv1alpha1.Retention{TTLAfterSucceeded: &metav1.Duration{Duration: time.Hour}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				require.True(t, hasRetentionParams(tc.r))
			})
		}
	})
}

func TestResolveRetention(t *testing.T) {
	policyRetention := &buildv1alpha1.Retention{SucceededLimit: ptr.To(int32(5))}

	t.Run("yields nil when policy is nil and ImageBuild omits retention", func(t *testing.T) {
		require.Nil(t, resolveRetention(newImageBuild("ib", "ns"), nil))
	})

	t.Run("yields nil when policy omits retention and ImageBuild omits retention", func(t *testing.T) {
		require.Nil(t, resolveRetention(newImageBuild("ib", "ns"), newImageBuildPolicy()))
	})

	t.Run("yields nil when policy retention is empty and ImageBuild omits retention", func(t *testing.T) {
		policy := newImageBuildPolicy()
		policy.Spec.Retention = &buildv1alpha1.Retention{}
		require.Nil(t, resolveRetention(newImageBuild("ib", "ns"), policy))
	})

	t.Run("yields nil when ImageBuild has empty retention object despite policy defaults", func(t *testing.T) {
		ib := newImageBuild("ib", "ns")
		ib.Spec.Retention = &buildv1alpha1.Retention{}
		policy := newImageBuildPolicy()
		policy.Spec.Retention = policyRetention
		require.Nil(t, resolveRetention(ib, policy))
	})

	t.Run("uses policy retention when ImageBuild omits retention", func(t *testing.T) {
		policy := newImageBuildPolicy()
		policy.Spec.Retention = policyRetention
		resolved := resolveRetention(newImageBuild("ib", "ns"), policy)
		require.Same(t, policy.Spec.Retention, resolved)
	})

	t.Run("uses ImageBuild retention over policy when both set", func(t *testing.T) {
		ib := newImageBuild("ib", "ns")
		ib.Spec.Retention = &buildv1alpha1.Retention{FailedLimit: ptr.To(int32(9))}
		policy := newImageBuildPolicy()
		policy.Spec.Retention = policyRetention
		resolved := resolveRetention(ib, policy)
		require.Same(t, ib.Spec.Retention, resolved)
	})
}

func TestNewBuildRetention(t *testing.T) {
	t.Run("returns nil when retention is nil", func(t *testing.T) {
		require.Nil(t, newBuildRetention(nil))
	})

	t.Run("maps set fields and leaves others unset", func(t *testing.T) {
		d := &metav1.Duration{Duration: 30 * time.Minute}
		buildRetention := newBuildRetention(&buildv1alpha1.Retention{
			FailedLimit:       ptr.To(int32(3)),
			TTLAfterSucceeded: d,
		})
		require.NotNil(t, buildRetention)
		require.NotNil(t, buildRetention.FailedLimit)
		require.Equal(t, uint(3), *buildRetention.FailedLimit)
		require.Nil(t, buildRetention.SucceededLimit)
		require.Nil(t, buildRetention.TTLAfterFailed)
		require.NotNil(t, buildRetention.TTLAfterSucceeded)
		require.Equal(t, *d, *buildRetention.TTLAfterSucceeded)
	})
}

func TestReconcileBuildRunRetention(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	baseBuild := &shipwright.Build{
		ObjectMeta: metav1.ObjectMeta{Name: buildNameFor(ib), Namespace: ib.Namespace},
		Spec: shipwright.BuildSpec{Retention: &shipwright.BuildRetention{
			FailedLimit: ptr.To(uint(1)), SucceededLimit: ptr.To(uint(1)),
		}},
	}
	now := time.Now()
	buildRuns := []*shipwright.BuildRun{
		newRetainedBuildRun(ib, "default", buildNameFor(ib), now.Add(-4*time.Hour), corev1.ConditionTrue),
		newRetainedBuildRun(ib, "success-old", "push-build-old", now.Add(-2*time.Hour), corev1.ConditionTrue),
		newRetainedBuildRun(ib, "success-new", "push-build-new", now.Add(-time.Hour), corev1.ConditionTrue),
		newRetainedBuildRun(ib, "failed", "request-build", now.Add(-3*time.Hour), corev1.ConditionFalse),
	}
	objects := make([]client.Object, 0, 2+2*len(buildRuns))
	objects = append(objects, ib, baseBuild)
	for _, buildRun := range buildRuns {
		objects = append(objects, buildRun)
		if buildRun.Spec.BuildName() != baseBuild.Name {
			objects = append(objects, &shipwright.Build{ObjectMeta: metav1.ObjectMeta{
				Name: buildRun.Spec.BuildName(), Namespace: ib.Namespace,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: buildv1alpha1.GroupVersion.String(),
					Kind:       "ImageBuild",
					Name:       ib.Name,
					UID:        ib.UID,
					Controller: ptr.To(true),
				}},
			}})
		}
	}
	r, c := newReconciler(t, objects...)

	require.NoError(t, r.reconcileBuildRunRetention(ctx, ib))

	remaining := &shipwright.BuildRunList{}
	require.NoError(t, c.List(ctx, remaining, client.InNamespace(ib.Namespace)))
	require.Len(t, remaining.Items, 2)
	require.ElementsMatch(t, []string{"success-new", "failed"}, []string{remaining.Items[0].Name, remaining.Items[1].Name})
	for _, buildRun := range buildRuns {
		if buildRun.Spec.BuildName() == baseBuild.Name {
			continue
		}
		build := &shipwright.Build{}
		err := c.Get(ctx, client.ObjectKey{Namespace: ib.Namespace, Name: buildRun.Spec.BuildName()}, build)
		require.True(t, apierrors.IsNotFound(err))
	}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(baseBuild), &shipwright.Build{}))
}

func TestDeleteOrphanedBuilds(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.UID = "owner"
	ib.Status.PendingRebuildRequests = []buildv1alpha1.ImageBuildRebuildRequest{{ID: "queued"}}
	pendingName := uniqueBuildName(ib.Name, "rebuild", "queued", 1, 57) + "-build"
	owners := newRetainedBuildRun(ib, "owner", "", time.Now(), corev1.ConditionUnknown).OwnerReferences
	makeBuild := func(name string) *shipwright.Build {
		return &shipwright.Build{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ib.Namespace, OwnerReferences: owners,
			Labels: map[string]string{buildv1alpha1.LabelKeyParentImageBuild: ib.Name},
		}}
	}
	orphan := makeBuild("expired-buildrun-build")
	active := makeBuild("active-build")
	pending := makeBuild(pendingName)
	stable := makeBuild(buildNameFor(ib))
	br := newRetainedBuildRun(ib, "active", active.Name, time.Now(), corev1.ConditionUnknown)
	br.Labels = nil
	r, c := newReconciler(t, ib, orphan, active, pending, stable, br)

	require.NoError(t, r.deleteOrphanedBuilds(ctx, ib))
	require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(orphan), &shipwright.Build{})))
	for _, build := range []*shipwright.Build{active, pending, stable} {
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(build), &shipwright.Build{}))
	}
}

func TestPruneBuildRunsKeepsLastBuildRunRef(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Status.LastBuildRunRef = "latest"
	latest := newRetainedBuildRun(ib, "latest", buildNameFor(ib), time.Now(), corev1.ConditionTrue)
	older := newRetainedBuildRun(ib, "older", buildNameFor(ib), time.Now().Add(-time.Hour), corev1.ConditionTrue)
	r, c := newReconciler(t, ib, latest, older)

	require.NoError(t, r.pruneBuildRuns(ctx, ib, []*shipwright.BuildRun{older, latest}, ptr.To(uint(0))))

	remaining := &shipwright.BuildRun{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(latest), remaining))
	require.Equal(t, ib.Status.LastBuildRunRef, remaining.Name)
	require.Error(t, c.Get(ctx, client.ObjectKeyFromObject(older), &shipwright.BuildRun{}))
}

func newRetainedBuildRun(
	ib *buildv1alpha1.ImageBuild,
	name, buildName string,
	completed time.Time,
	status corev1.ConditionStatus,
) *shipwright.BuildRun {
	br := &shipwright.BuildRun{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ib.Namespace,
			Labels: map[string]string{buildv1alpha1.LabelKeyParentImageBuild: ib.Name},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: buildv1alpha1.GroupVersion.String(),
				Kind:       "ImageBuild",
				Name:       ib.Name,
				UID:        ib.UID,
				Controller: ptr.To(true),
			}},
		},
		Spec:   shipwright.BuildRunSpec{Build: shipwright.ReferencedBuild{Name: ptr.To(buildName)}},
		Status: shipwright.BuildRunStatus{CompletionTime: ptr.To(metav1.NewTime(completed))},
	}
	br.Status.SetCondition(&shipwright.Condition{Type: shipwright.Succeeded, Status: status})
	return br
}
