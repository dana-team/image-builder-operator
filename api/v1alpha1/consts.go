package v1alpha1

// Label and annotation keys for resources managed by this API group.
var (
	LabelKeyParentImageBuild = GroupVersion.Group + "/parent-imagebuild"
	LabelKeyOnPushEnabled    = GroupVersion.Group + "/onpush-enabled"
	LabelKeyRebuildMode      = GroupVersion.Group + "/rebuild-mode"

	AnnotationKeyLastBuildSpec  = GroupVersion.Group + "/last-build-spec"
	AnnotationKeyRebuildRequest = GroupVersion.Group + "/rebuild-request"
)

const (
	// MaxPendingOnPushEvents bounds the durable webhook trigger queue per ImageBuild.
	MaxPendingOnPushEvents = 100
	// MaxCompletedOnPushEvents bounds retained webhook keys used for deduplication.
	MaxCompletedOnPushEvents = 100
)
