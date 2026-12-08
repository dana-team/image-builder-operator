package imagebuild

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	shipwright "github.com/shipwright-io/build/pkg/apis/build/v1beta1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestComputeLatestImage(t *testing.T) {
	ib := newImageBuild("ib-"+t.Name(), "ns-"+t.Name())

	t.Run("reports digest when output reference is untagged", func(t *testing.T) {
		br := &shipwright.BuildRun{Spec: shipwright.BuildRunSpec{Output: &shipwright.Image{Image: outputImageRepo}}}
		br.Status.Output = &shipwright.Output{Digest: "sha256:abc"}
		require.Equal(t, outputImageRepo+"@sha256:abc", computeLatestImage(ib, br))
	})

	t.Run("records the published tag and digest when available", func(t *testing.T) {
		ibCopy := ib.DeepCopy()
		ibCopy.Spec.Output.Image = outputImageRepo + ":v1"
		br := &shipwright.BuildRun{Status: shipwright.BuildRunStatus{Output: &shipwright.Output{Digest: "sha256:abc"}}}
		require.Equal(t, ibCopy.Spec.Output.Image+"@sha256:abc", computeLatestImage(ibCopy, br))
	})

	t.Run("keeps tagged image when no digest is present", func(t *testing.T) {
		ibCopy := ib.DeepCopy()
		ibCopy.Spec.Output.Image = outputImageRepo + ":v1"
		br := &shipwright.BuildRun{}
		require.Equal(t, outputImageRepo+":v1", computeLatestImage(ibCopy, br))
	})

	t.Run("uses the BuildRun output over the captured Build image", func(t *testing.T) {
		br := &shipwright.BuildRun{Spec: shipwright.BuildRunSpec{
			Output: &shipwright.Image{Image: outputImageV123},
		}}
		br.Status.BuildSpec = &shipwright.BuildSpec{Output: shipwright.Image{Image: outputImageRepo}}
		require.Equal(t, outputImageV123, computeLatestImage(ib, br))
	})

	t.Run("returns empty when image has no tag or digest", func(t *testing.T) {
		ibCopy := ib.DeepCopy()
		ibCopy.Spec.Output.Image = outputImageRepo
		br := &shipwright.BuildRun{}
		require.Empty(t, computeLatestImage(ibCopy, br))
	})
}

func TestValidateOutputImage(t *testing.T) {
	for _, tc := range []struct {
		image   string
		wantErr bool
	}{
		{image: "registry.example.com:5000/team/app"},
		{image: "registry.example.com/team/app"},
		{image: "registry.example.com/team/app:dev", wantErr: true},
		{image: "registry.example.com/team/app@sha256:abcd", wantErr: true},
		{image: "registry.example.com/team/app:bad/tag", wantErr: true},
	} {
		t.Run(tc.image, func(t *testing.T) {
			err := validateOutputImage(tc.image)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestIsTagOrDigestPresent(t *testing.T) {
	digest := sha256.Sum256([]byte("digest"))

	tests := []struct {
		name     string
		image    string
		expected bool
	}{
		{name: "returns false for invalid image reference", image: "not a valid image@@@", expected: false},
		{name: "returns true when image has a tag", image: "registry.example.com/team/app:v1", expected: true},
		{name: "returns true when image has a digest", image: "registry.example.com/team/app@sha256:" + fmt.Sprintf("%x", digest), expected: true},
		{name: "returns false when image has no tag or digest", image: "registry.example.com/team/app", expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, isTagOrDigestPresent(tt.image))
		})
	}
}

func TestGetLastBuildRunConfirmsCacheMiss(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Status.LastBuildRunRef = "ib-rebuild-1"
	br := &shipwright.BuildRun{ObjectMeta: metav1.ObjectMeta{
		Name: ib.Status.LastBuildRunRef, Namespace: ib.Namespace,
	}}
	r, apiClient := newReconciler(t, ib, br)
	r.Client = fake.NewClientBuilder().
		WithScheme(r.Scheme).
		WithObjects(ib).
		Build()
	r.APIReader = apiClient

	got, err := r.getLastBuildRun(ctx, ib)

	require.NoError(t, err)
	require.Equal(t, br.Name, got.Name)
}

func TestGetLastBuildRunReturnsNilWhenMissingFromAPI(t *testing.T) {
	ctx := context.Background()
	ib := newImageBuild("ib", "ns")
	ib.Status.LastBuildRunRef = "missing"
	r, apiClient := newReconciler(t, ib)
	r.Client = fake.NewClientBuilder().
		WithScheme(r.Scheme).
		WithObjects(ib).
		Build()
	r.APIReader = apiClient

	got, err := r.getLastBuildRun(ctx, ib)

	require.NoError(t, err)
	require.Nil(t, got)
}
