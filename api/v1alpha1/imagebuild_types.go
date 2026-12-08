/*
Copyright 2023.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ImageBuildSourceType defines the type of source code input for an ImageBuild.
type ImageBuildSourceType string

// ImageBuildSourceTypeGit indicates a Git repository source.
const ImageBuildSourceTypeGit ImageBuildSourceType = "Git"

// ImageBuildRebuildMode defines the strategy used to trigger image rebuilds.
type ImageBuildRebuildMode string

const (
	// ImageBuildRebuildModeOnPush rebuilds the image when a matching Git push is received.
	ImageBuildRebuildModeOnPush ImageBuildRebuildMode = "OnPush"
)

// ImageBuildFileMode indicates whether a Dockerfile/Containerfile is expected in the source.
type ImageBuildFileMode string

const (
	// ImageBuildFileModePresent selects a buildfile-based build strategy.
	ImageBuildFileModePresent ImageBuildFileMode = "Present"
	// ImageBuildFileModeAbsent selects a non-buildfile-based build strategy.
	ImageBuildFileModeAbsent ImageBuildFileMode = "Absent"
)

// ImageBuildFile configures the build strategy based on the presence of a Dockerfile/Containerfile.
type ImageBuildFile struct {
	// +kubebuilder:validation:Enum=Present;Absent
	// Mode selects whether the source is expected to contain a Dockerfile/Containerfile.
	// Present: use a buildfile-based strategy; Absent: use a non-buildfile-based strategy.
	Mode ImageBuildFileMode `json:"mode"`
}

// ImageBuildSpec defines the desired state of an ImageBuild.
// +kubebuilder:validation:XValidation:rule="!has(self.output.image) || !self.output.image.contains('@')",message="output.image must be a writable image reference without a digest"
// +kubebuilder:validation:XValidation:rule="self.output.image.matches('^[^@]+:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$')",message="output.image must include a valid writable image tag"
type ImageBuildSpec struct {
	// Source refers to the location where the source code is.
	Source ImageBuildSource `json:"source"`

	// BuildFile indicates whether the source should be built using a buildfile-based or non-buildfile-based strategy.
	BuildFile ImageBuildFile `json:"buildFile"`

	// +optional
	// Rebuild controls rebuild behavior.
	Rebuild *ImageBuildRebuild `json:"rebuild,omitempty"`

	// Output refers to the location where the built image would be pushed.
	Output ImageBuildOutput `json:"output"`

	// +optional
	// OnPush configures webhook-triggered rebuilds.
	OnPush *ImageBuildOnPush `json:"onPush,omitempty"`

	// +optional
	// Retention configures completed-build retention.
	Retention *Retention `json:"retention,omitempty"`
}

// ImageBuildSource describes the source code location for an ImageBuild.
type ImageBuildSource struct {
	// +kubebuilder:validation:Enum=Git
	// Type is the type of source code used as input for the build.
	// Supported values: "Git".
	Type ImageBuildSourceType `json:"type"`

	// Git contains the details for obtaining source code from a git repository.
	Git ImageBuildGitSource `json:"git"`

	// +optional
	// ContextDir is a path to a subdirectory within the source code that should
	// be used as the build root directory.
	ContextDir string `json:"contextDir,omitempty"`
}

// ImageBuildGitSource contains the details for obtaining source code from a Git repository.
type ImageBuildGitSource struct {
	// +kubebuilder:validation:MinLength=1
	// URL describes the URL of the Git repository.
	URL string `json:"url"`

	// +optional
	// Revision describes the Git revision (e.g., branch, tag, commit SHA, etc.)
	// to fetch.
	Revision string `json:"revision,omitempty"`

	// +optional
	// CloneSecret references a Secret that contains credentials to access the
	// repository.
	CloneSecret *corev1.LocalObjectReference `json:"cloneSecret,omitempty"`
}

// ImageBuildRebuild configures the rebuild behavior of an ImageBuild.
type ImageBuildRebuild struct {
	// +kubebuilder:validation:Enum=OnPush
	// Mode selects the rebuild strategy.
	Mode ImageBuildRebuildMode `json:"mode"`
}

// ImageBuildOutput defines where the built image is pushed.
type ImageBuildOutput struct {
	// Image is the reference of the image.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// +optional
	// PushSecret describes the secret name for pushing a container image.
	PushSecret *corev1.LocalObjectReference `json:"pushSecret,omitempty"`
}

// ImageBuildOnPush configures webhook-triggered rebuilds on Git pushes.
type ImageBuildOnPush struct {
	// WebhookSecretRef references the Secret used to verify webhook requests.
	WebhookSecretRef corev1.SecretKeySelector `json:"webhookSecretRef"`
}

// ImageBuildStatus defines the observed state of an ImageBuild.
type ImageBuildStatus struct {
	// +optional
	// ObservedGeneration is the .metadata.generation last processed by the
	// controller.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// +optional
	// BuildRef references the associated Build.
	BuildRef string `json:"buildRef,omitempty"`

	// +optional
	// Conditions represent the latest available observations of the ImageBuild's
	// state.
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// +optional
	// LatestImage is the last successfully produced image reference.
	LatestImage string `json:"latestImage,omitempty"`

	// +optional
	// LastBuildRunRef is a reference to the last BuildRun
	// created for this ImageBuild.
	LastBuildRunRef string `json:"lastBuildRunRef,omitempty"`

	// +optional
	// BuildRunCounter is incremented each time a BuildRun is created and is
	// used to generate deterministic BuildRun names.
	BuildRunCounter int64 `json:"buildRunCounter,omitempty"`

	// +optional
	// OnPush stores push-trigger state.
	OnPush *ImageBuildOnPushStatus `json:"onPush,omitempty"`

	// PendingRebuildRequests stores rebuild requests waiting for an active build to finish.
	// +optional
	PendingRebuildRequests []ImageBuildRebuildRequest `json:"pendingRebuildRequests,omitempty"`
}

// ImageBuildRebuildRequest captures the inputs for one on-demand build.
type ImageBuildRebuildRequest struct {
	Value     string           `json:"value"`
	Source    ImageBuildSource `json:"source"`
	BuildFile ImageBuildFile   `json:"buildFile"`
	Output    ImageBuildOutput `json:"output"`
}

// ImageBuildOnPushEvent records the details of a received webhook event.
type ImageBuildOnPushEvent struct {
	// Ref is the git ref from the webhook payload.
	// +optional
	Ref string `json:"ref,omitempty"`

	// CommitSHA is the commit SHA from the webhook payload.
	// +optional
	CommitSHA string `json:"commitSHA,omitempty"`

	// ReceivedAt is when the webhook was received.
	// +optional
	ReceivedAt metav1.Time `json:"receivedAt,omitempty"`
}

// ImageBuildOnPushLastTriggered records the last BuildRun triggered by a webhook event.
type ImageBuildOnPushLastTriggered struct {
	// Name is the name of the last BuildRun created from a push trigger.
	// +optional
	Name string `json:"name,omitempty"`

	// Ref is the branch or tag ref that triggered the last BuildRun.
	// +optional
	Ref string `json:"ref,omitempty"`

	// CommitSHA is the commit SHA that triggered the last BuildRun.
	// +optional
	CommitSHA string `json:"commitSHA,omitempty"`

	// TriggeredAt is when the last BuildRun was created from a push trigger.
	// +optional
	TriggeredAt metav1.Time `json:"triggeredAt,omitempty"`
}

// ImageBuildOnPushStatus holds the push-trigger state for an ImageBuild.
type ImageBuildOnPushStatus struct {
	// LastReceived is the last received webhook event.
	// +optional
	LastReceived *ImageBuildOnPushEvent `json:"lastReceived,omitempty"`

	// Pending is the FIFO queue of push triggers waiting to build.
	// +kubebuilder:validation:MaxItems=100
	// +optional
	Pending []ImageBuildOnPushEvent `json:"pending,omitempty"`

	// Completed contains the most recent completed push event keys for deduplication.
	// +kubebuilder:validation:MaxItems=100
	// +optional
	Completed []ImageBuildOnPushEventKey `json:"completed,omitempty"`

	// LastTriggeredBuildRun references the last BuildRun created from a push trigger.
	// +optional
	LastTriggeredBuildRun *ImageBuildOnPushLastTriggered `json:"lastTriggeredBuildRun,omitempty"`

	// TriggerCounter is used to derive deterministic BuildRun names for push triggers.
	// +optional
	TriggerCounter int64 `json:"triggerCounter,omitempty"`
}

// ImageBuildOnPushEventKey identifies a completed push event for deduplication.
type ImageBuildOnPushEventKey struct {
	Ref       string `json:"ref"`
	CommitSHA string `json:"commitSHA"`
}

// ImageBuild is the Schema for the ImageBuilds API.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ib
type ImageBuild struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec defines the desired state of the ImageBuild.
	Spec ImageBuildSpec `json:"spec,omitempty"`
	// Status defines the observed state of the ImageBuild.
	Status ImageBuildStatus `json:"status,omitempty"`
}

// ImageBuildList contains a list of ImageBuild resources.
// +kubebuilder:object:root=true
type ImageBuildList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ImageBuild `json:"items"`
}
