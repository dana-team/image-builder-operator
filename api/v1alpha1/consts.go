package v1alpha1

// Label and annotation keys for resources managed by this API group.
var (
	LabelKeyParentImageBuild = GroupVersion.Group + "/parent-imagebuild"
	LabelKeyOnPushEnabled    = GroupVersion.Group + "/onpush-enabled"
)

// Annotation keys for resources managed by this API group.
var (
	// AnnotationKeyRebuildRequest stores one requested output tag.
	AnnotationKeyRebuildRequest = GroupVersion.Group + "/rebuild-request"
)

const (
	// MaxImageBuildRequests bounds accepted but uncompleted requests.
	MaxImageBuildRequests = 100
)
