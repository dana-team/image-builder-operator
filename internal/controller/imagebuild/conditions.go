package imagebuild

// Condition types and reasons used in ImageBuild status conditions.
const (
	TypeReady          = "Ready"
	TypeBuildSucceeded = "BuildSucceeded"

	ReasonBuildReconcileFailed  = "BuildReconcileFailed"
	ReasonBuildConflict         = "BuildConflict"
	ReasonBuildStrategyNotFound = "BuildStrategyNotFound"
	ReasonMissingPolicy         = "MissingPolicy"
	ReasonReconciled            = "Reconciled"

	ReasonBuildRunReconcileFailed = "BuildRunReconcileFailed"
	ReasonBuildRunConflict        = "BuildRunConflict"
	ReasonBuildRunPending         = "BuildRunPending"
	ReasonBuildRunRunning         = "BuildRunRunning"
	ReasonBuildRunSucceeded       = "BuildRunSucceeded"
	ReasonBuildRunFailed          = "BuildRunFailed"

	ReasonWebhookSecretMissing     = "WebhookSecretMissing"
	ReasonWebhookSecretInvalidKey  = "WebhookSecretInvalidKey"
	ReasonInvalidOutputImage       = "InvalidOutputImage"
	ReasonInvalidRebuildRequest    = "InvalidRebuildRequest"
	ReasonConflictingBuildTriggers = "ConflictingBuildTriggers"
	ReasonRebuildQueueFull         = "RebuildQueueFull"
)
