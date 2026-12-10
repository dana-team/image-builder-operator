// Package git implements the Git webhook handler for push-trigger rebuilds.
package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	buildv1alpha1 "github.com/dana-team/image-builder-operator/api/v1alpha1"
	distref "github.com/distribution/reference"
	"github.com/gitsight/go-vcsurl"
	"github.com/go-git/go-git/v5/plumbing"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// WebhookPath is the HTTP path the git webhook handler is registered at.
const WebhookPath = "/webhooks/git"

// Sentinel errors for webhook handling.
var (
	errMethodNotAllowed        = errors.New("method not allowed")
	errUnsupportedWebhook      = errors.New("unsupported webhook event: only GitHub and GitLab push events are supported")
	errMissingOnPush           = errors.New("missing spec.onPush")
	errMissingWebhookSecretKey = errors.New("missing key in webhook secret")
	errMissingPushEventFields  = errors.New("missing required fields: ref or non-empty clone URLs")
	errPushQueueFull           = errors.New("pending push queue is full")
)

// Handler handles incoming Git webhook requests and triggers push-trigger rebuilds for matching ImageBuilds.
type Handler struct {
	Client        client.Client
	EventRecorder events.EventRecorder
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	logger := log.FromContext(ctx).WithName("git-webhook")

	body, provider, err := h.detectProvider(r)
	if err != nil {
		if errors.Is(err, errMethodNotAllowed) {
			http.Error(w, err.Error(), http.StatusMethodNotAllowed)
		} else {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		return
	}

	event, err := provider.ReadPushEvent(body)
	if err != nil {
		logger.Error(err, "failed to read push event", "provider", provider.Name())
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}

	var list buildv1alpha1.ImageBuildList
	if err := h.Client.List(ctx, &list, client.MatchingLabels{buildv1alpha1.LabelKeyOnPushEnabled: "true"}); err != nil {
		logger.Error(err, "failed to list imagebuilds")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	eventRepoIdentities := make([]string, len(event.cloneURLs))
	for i, cloneURL := range event.cloneURLs {
		eventRepoIdentities[i] = repoIdentity(cloneURL)
	}

	matches := make([]buildv1alpha1.ImageBuild, 0, len(list.Items))
	for _, ib := range list.Items {
		if ib.Spec.Rebuild == nil ||
			ib.Spec.Rebuild.Mode != buildv1alpha1.ImageBuildRebuildModeOnPush ||
			ib.Spec.Source.Type != buildv1alpha1.ImageBuildSourceTypeGit ||
			ib.Spec.Source.Git.URL == "" ||
			ib.Spec.Source.Git.Revision == "" ||
			!matchesRef(ib, event) {
			continue
		}
		specID := repoIdentity(ib.Spec.Source.Git.URL)
		matched := false
		for _, id := range eventRepoIdentities {
			if specID == id {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		matches = append(matches, ib)
	}

	if len(matches) == 0 {
		logger.Info("webhook ignored: no matching ImageBuild found", "repo", event.cloneURLs[0], "ref", event.ref)
		w.WriteHeader(http.StatusAccepted)
		return
	}

	now := metav1.Now()
	var authenticatedCount int
	queueFull := false
	for _, ib := range matches {

		secret, err := getWebhookSecret(ctx, h.Client, &ib)
		if err != nil {
			logger.Error(err, "failed to resolve webhook secret", "name", ib.Name, "namespace", ib.Namespace)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}

		if err := provider.Authenticate(r, body, secret); err != nil {
			continue
		}

		authenticatedCount++
		if err := h.patchOnPushStatus(ctx, &ib, event, now); err != nil {
			if errors.Is(err, errPushQueueFull) {
				queueFull = true
				continue
			}
			logger.Error(err, "failed to update imagebuild status", "name", ib.Name, "namespace", ib.Namespace)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}

		if h.EventRecorder != nil {
			h.EventRecorder.Eventf(&ib, nil, corev1.EventTypeNormal, "WebhookAccepted", "Accepted",
				"git webhook accepted for %s/%s", ib.Namespace, ib.Name)
		}
	}

	if authenticatedCount == 0 {
		http.Error(w, "unauthenticated", http.StatusUnauthorized)
		return
	}
	if queueFull {
		http.Error(w, "pending trigger queue is full; retry later", http.StatusServiceUnavailable)
		return
	}

	w.WriteHeader(http.StatusAccepted)
}

func matchesRef(ib buildv1alpha1.ImageBuild, event *pushEvent) bool {
	if event.commitSHA == "" || !validOutputImage(ib.Spec.Output.Image) {
		return false
	}
	if event.ref == plumbing.NewBranchReferenceName(ib.Spec.Source.Git.Revision).String() {
		return true
	}
	tagRefPrefix := plumbing.NewTagReferenceName("").String()
	if !strings.HasPrefix(event.ref, tagRefPrefix) {
		return false
	}
	tag := strings.TrimPrefix(event.ref, tagRefPrefix)
	return tag != "" && distref.TagRegexp.FindString(tag) == tag
}

func (h *Handler) detectProvider(r *http.Request) ([]byte, webhookProvider, error) {
	if r.Method != http.MethodPost {
		return nil, nil, fmt.Errorf("%w: %s", errMethodNotAllowed, r.Method)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read body: %w", err)
	}

	for _, p := range []webhookProvider{&githubProvider{}, &gitlabProvider{}} {
		if p.Detect(r) {
			return body, p, nil
		}
	}

	return nil, nil, errUnsupportedWebhook
}

func (h *Handler) patchOnPushStatus(
	ctx context.Context, ib *buildv1alpha1.ImageBuild,
	event *pushEvent, now metav1.Time,
) error {
	if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &buildv1alpha1.ImageBuild{}
		if err := h.Client.Get(ctx, types.NamespacedName{Name: ib.Name, Namespace: ib.Namespace}, latest); err != nil {
			return fmt.Errorf("failed to get ImageBuild %s/%s: %w", ib.Namespace, ib.Name, err)
		}
		orig := latest.DeepCopy()
		if latest.Status.OnPush == nil {
			latest.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{}
		}
		onPushEvent := &buildv1alpha1.ImageBuildOnPushEvent{
			Ref:        event.ref,
			CommitSHA:  event.commitSHA,
			ReceivedAt: now,
		}
		latest.Status.OnPush.LastReceived = onPushEvent
		if isDuplicatePush(latest.Status.OnPush, *onPushEvent) {
			return h.Client.Status().Patch(ctx, latest, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
		}
		if len(latest.Status.OnPush.Pending) >= buildv1alpha1.MaxPendingOnPushEvents {
			return errPushQueueFull
		}
		latest.Status.OnPush.Pending = append(latest.Status.OnPush.Pending, *onPushEvent)
		return h.Client.Status().Patch(ctx, latest, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
	}); err != nil {
		return fmt.Errorf("failed to patch push-trigger status for %s/%s: %w", ib.Namespace, ib.Name, err)
	}

	return nil
}

func isDuplicatePush(status *buildv1alpha1.ImageBuildOnPushStatus, event buildv1alpha1.ImageBuildOnPushEvent) bool {
	if status == nil {
		return false
	}
	last := status.LastTriggeredBuildRun
	if last != nil && last.Ref == event.Ref && last.CommitSHA == event.CommitSHA {
		return true
	}
	for _, pending := range status.Pending {
		if pending.Ref == event.Ref && pending.CommitSHA == event.CommitSHA {
			return true
		}
	}
	for _, completed := range status.Completed {
		if completed.Ref == event.Ref && completed.CommitSHA == event.CommitSHA {
			return true
		}
	}
	return false
}

func validOutputImage(image string) bool {
	named, err := distref.ParseNormalizedNamed(image)
	if err != nil {
		return false
	}
	tagged, ok := named.(distref.Tagged)
	if !ok || distref.TagRegexp.FindString(tagged.Tag()) != tagged.Tag() {
		return false
	}
	_, digested := named.(distref.Digested)
	return !digested
}

func getWebhookSecret(ctx context.Context, c client.Client, ib *buildv1alpha1.ImageBuild) ([]byte, error) {
	if ib.Spec.OnPush == nil {
		return nil, errMissingOnPush
	}
	ref := ib.Spec.OnPush.WebhookSecretRef
	sec := &corev1.Secret{}
	key := types.NamespacedName{
		Name:      ref.Name,
		Namespace: ib.Namespace,
	}
	if err := c.Get(ctx, key, sec); err != nil {
		return nil, fmt.Errorf("failed to get webhook secret %s/%s: %w", key.Namespace, key.Name, err)
	}
	val, ok := sec.Data[ref.Key]
	if !ok || len(val) == 0 {
		return nil, fmt.Errorf("%w: %q in secret %s/%s", errMissingWebhookSecretKey, ref.Key, key.Namespace, key.Name)
	}
	return val, nil
}

// repoIdentity returns a string derived from a Git remote URL. Two inputs refer to the
// same repository when their returned strings are equal.
func repoIdentity(remoteURL string) string {
	s := strings.TrimSpace(remoteURL)
	if s == "" {
		return ""
	}
	info, err := vcsurl.Parse(s)
	if err != nil || info.ID == "" {
		return normalizeRepoURL(remoteURL)
	}
	return strings.ToLower(info.ID)
}

func normalizeRepoURL(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ToLower(s)
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, ".git")
	return s
}

func newPushEvent(cloneURLs []string, ref, commitSHA string) (*pushEvent, error) {
	if strings.TrimSpace(ref) == "" || strings.TrimSpace(commitSHA) == "" || len(cloneURLs) == 0 {
		return nil, errMissingPushEventFields
	}
	tagRefPrefix := plumbing.NewTagReferenceName("").String()
	if strings.HasPrefix(ref, tagRefPrefix) {
		tag := strings.TrimPrefix(ref, tagRefPrefix)
		if tag == "" || distref.TagRegexp.FindString(tag) != tag {
			return nil, errMissingPushEventFields
		}
	}
	return &pushEvent{cloneURLs: cloneURLs, ref: ref, commitSHA: commitSHA}, nil
}

func appendTrimmedNonEmpty(elems ...string) []string {
	var out []string
	for _, s := range elems {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
