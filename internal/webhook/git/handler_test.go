package git

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	buildv1alpha1 "github.com/dana-team/image-builder-operator/api/v1alpha1"
	"github.com/google/go-github/v69/github"
	shipwright "github.com/shipwright-io/build/pkg/apis/build/v1beta1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var errFake = errors.New("fake error")

const (
	refHeadsMain      = "refs/heads/main"
	revisionMain      = "main"
	webhookSecretName = "webhook-secret"
	webhookSecretKey  = "token"

	gitlabRepoURL   = "https://gitlab.example/group/repo.git"
	gitlabRepoImage = "registry.example.com/team/app:latest"
	githubRepoURL   = "https://github.com/Org/Repo.git/"
	gitlabPushHook  = "Push Hook"
	fakeToken       = "fake-token"
	activeCommitSHA = "active-commit"
)

func TestServeHTTP(t *testing.T) {
	t.Run("no match", func(t *testing.T) {
		c := newClient(t)
		h := &Handler{Client: c}

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewBufferString(gitlabPushPayload("https://example.com/none.git")))
		req.Header.Set(gitlabEventHeader, gitlabPushHook)
		req.Header.Set(gitlabAuthHeader, fakeToken)
		rr := httptest.NewRecorder()

		h.ServeHTTP(rr, req.WithContext(context.Background()))
		require.Equal(t, http.StatusAccepted, rr.Code)
	})

	t.Run("rejects invalid payload", func(t *testing.T) {
		c := newClient(t)
		h := &Handler{Client: c}

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewBufferString("{"))
		req.Header.Set(gitlabEventHeader, gitlabPushHook)
		req.Header.Set(gitlabAuthHeader, fakeToken)
		rr := httptest.NewRecorder()

		h.ServeHTTP(rr, req.WithContext(context.Background()))
		require.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("rejects Versioned tag push without commit SHA", func(t *testing.T) {
		c := newClient(t)
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath,
			bytes.NewBufferString(`{"ref":"refs/tags/v1.2.3","project":{"git_http_url":"`+gitlabRepoURL+`"}}`))
		req.Header.Set(gitlabEventHeader, gitlabPushHook)
		req.Header.Set(gitlabAuthHeader, fakeToken)
		rr := httptest.NewRecorder()

		(&Handler{Client: c}).ServeHTTP(rr, req)
		require.Equal(t, http.StatusBadRequest, rr.Code)
	})

	t.Run("accepts branch push", func(t *testing.T) {
		ib := newOnPushImageBuild(gitlabRepoURL)
		ib.Spec.Output = buildv1alpha1.ImageBuildOutput{Image: gitlabRepoImage}
		c := newClient(t,
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: webhookSecretName, Namespace: ib.Namespace}, Data: map[string][]byte{webhookSecretKey: []byte(fakeToken)}},
			ib,
		)
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewBufferString(gitlabPushPayload(gitlabRepoURL)))
		req.Header.Set(gitlabEventHeader, gitlabPushHook)
		req.Header.Set(gitlabAuthHeader, fakeToken)
		rr := httptest.NewRecorder()

		(&Handler{Client: c}).ServeHTTP(rr, req)
		require.Equal(t, http.StatusAccepted, rr.Code)
		updated := &buildv1alpha1.ImageBuild{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(ib), updated))
		require.Len(t, updated.Status.OnPush.Pending, 1)
	})

	t.Run("does not change pending trigger when status write fails", func(t *testing.T) {
		ib := newOnPushImageBuild(gitlabRepoURL)
		ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
			Pending: []buildv1alpha1.ImageBuildOnPushEvent{{Ref: refHeadsMain, CommitSHA: "previous"}},
		}
		c := newClient(t,
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: webhookSecretName, Namespace: ib.Namespace}, Data: map[string][]byte{webhookSecretKey: []byte(fakeToken)}},
			ib,
		)
		h := &Handler{Client: &statusPatchErrorClient{Client: c, err: errFake}}
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewBufferString(gitlabPushPayload(gitlabRepoURL)))
		req.Header.Set(gitlabEventHeader, gitlabPushHook)
		req.Header.Set(gitlabAuthHeader, fakeToken)
		rr := httptest.NewRecorder()

		h.ServeHTTP(rr, req)
		require.Equal(t, http.StatusInternalServerError, rr.Code)
		updated := &buildv1alpha1.ImageBuild{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(ib), updated))
		require.Equal(t, "previous", updated.Status.OnPush.Pending[0].CommitSHA)
	})

	t.Run("fails on list error", func(t *testing.T) {
		c := newClient(t)
		h := &Handler{Client: &listErrorClient{Client: c, err: errFake}}

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewBufferString(gitlabPushPayload("https://example.com/repo.git")))
		req.Header.Set(gitlabEventHeader, gitlabPushHook)
		req.Header.Set(gitlabAuthHeader, fakeToken)
		rr := httptest.NewRecorder()

		h.ServeHTTP(rr, req.WithContext(context.Background()))
		require.Equal(t, http.StatusInternalServerError, rr.Code)
	})

	t.Run("rejects unauthenticated webhook", func(t *testing.T) {
		ib := newOnPushImageBuild(gitlabRepoURL)
		c := newClient(t,
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: webhookSecretName, Namespace: ib.Namespace}, Data: map[string][]byte{webhookSecretKey: []byte("expected")}},
			ib,
		)
		h := &Handler{Client: c}

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewBufferString(gitlabPushPayload(gitlabRepoURL)))
		req.Header.Set(gitlabEventHeader, gitlabPushHook)
		req.Header.Set(gitlabAuthHeader, "wrong")
		rr := httptest.NewRecorder()

		h.ServeHTTP(rr, req.WithContext(context.Background()))
		require.Equal(t, http.StatusUnauthorized, rr.Code)
	})

	t.Run("fails when webhook secret key missing", func(t *testing.T) {
		ib := newOnPushImageBuild(gitlabRepoURL)
		c := newClient(t,
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: webhookSecretName, Namespace: ib.Namespace}, Data: map[string][]byte{}},
			ib,
		)
		h := &Handler{Client: c}

		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewBufferString(gitlabPushPayload(gitlabRepoURL)))
		req.Header.Set(gitlabEventHeader, gitlabPushHook)
		req.Header.Set(gitlabAuthHeader, fakeToken)
		rr := httptest.NewRecorder()

		h.ServeHTTP(rr, req.WithContext(context.Background()))
		require.Equal(t, http.StatusInternalServerError, rr.Code)
	})

	t.Run("method not allowed for non-POST requests", func(t *testing.T) {
		c := newClient(t)
		h := &Handler{Client: c}

		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, WebhookPath, nil)
		rr := httptest.NewRecorder()

		h.ServeHTTP(rr, req.WithContext(context.Background()))
		require.Equal(t, http.StatusMethodNotAllowed, rr.Code)
	})

	t.Run("rejects unsupported provider", func(t *testing.T) {
		c := newClient(t)
		h := &Handler{Client: c}

		body := `{"ref":"` + refHeadsMain + `","after":"abc","repository":{"html_url":"https://example.com/repo"}}`
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewBufferString(body))
		rr := httptest.NewRecorder()

		h.ServeHTTP(rr, req.WithContext(context.Background()))
		require.Equal(t, http.StatusBadRequest, rr.Code)
	})

	for _, tc := range []struct {
		name     string
		repoURL  string
		secret   []byte
		buildReq func(secret []byte) *http.Request
	}{
		{
			name:    "accepts valid GitLab push",
			repoURL: gitlabRepoURL,
			secret:  []byte("token"),
			buildReq: func(secret []byte) *http.Request {
				req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewBufferString(gitlabPushPayload(gitlabRepoURL)))
				req.Header.Set(gitlabEventHeader, gitlabPushHook)
				req.Header.Set(gitlabAuthHeader, string(secret))
				return req
			},
		},
		{
			name:    "accepts valid GitHub push",
			repoURL: githubRepoURL,
			secret:  []byte("s3cr3t"),
			buildReq: func(secret []byte) *http.Request {
				body := []byte(`{"ref":"` + refHeadsMain + `","after":"abc","repository":{"clone_url":"https://github.com/org/repo.git"}}`)
				return newGitHubPushRequest(body, secret)
			},
		},
		{
			name:    "GitHub push records pending commit when source uses SSH clone URL",
			repoURL: "git@github.com:Org/Repo.git",
			secret:  []byte("s3cr3t"),
			buildReq: func(secret []byte) *http.Request {
				body := []byte(`{"ref":"` + refHeadsMain + `","after":"abc","repository":{"clone_url":"https://github.com/org/repo.git"}}`)
				return newGitHubPushRequest(body, secret)
			},
		},
		{
			name:    "GitLab push records pending commit when source uses SSH clone URL",
			repoURL: "git@gitlab.example:group/repo.git",
			secret:  []byte("token"),
			buildReq: func(secret []byte) *http.Request {
				req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewBufferString(gitlabPushPayload(gitlabRepoURL)))
				req.Header.Set(gitlabEventHeader, gitlabPushHook)
				req.Header.Set(gitlabAuthHeader, string(secret))
				return req
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ib := newOnPushImageBuild(tc.repoURL)
			c := newClient(t,
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: webhookSecretName, Namespace: ib.Namespace}, Data: map[string][]byte{webhookSecretKey: tc.secret}},
				ib,
			)
			h := &Handler{Client: c}
			rr := httptest.NewRecorder()

			h.ServeHTTP(rr, tc.buildReq(tc.secret).WithContext(context.Background()))
			require.Equal(t, http.StatusAccepted, rr.Code)

			updated := &buildv1alpha1.ImageBuild{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(ib), updated))
			require.NotNil(t, updated.Status.OnPush, "OnPush status should be set")
			require.NotNil(t, updated.Status.OnPush.Pending, "Pending commit should be set")
			require.Equal(t, "abc", updated.Status.OnPush.Pending[0].CommitSHA)
		})
	}

	t.Run("accepts authenticated GitLab release tag", func(t *testing.T) {
		ib := newOnPushImageBuild(gitlabRepoURL)
		ib.Spec.Output = buildv1alpha1.ImageBuildOutput{Image: "registry.example.com/team/app:v1.2.3"}
		c := newClient(t,
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: webhookSecretName, Namespace: ib.Namespace}, Data: map[string][]byte{webhookSecretKey: []byte(fakeToken)}},
			ib,
		)
		h := &Handler{Client: c}
		payload := `{"ref":"refs/tags/v1.2.3","after":"abc","project":{"git_http_url":"` + gitlabRepoURL + `"}}`
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewBufferString(payload))
		req.Header.Set(gitlabEventHeader, gitlabPushHook)
		req.Header.Set(gitlabAuthHeader, fakeToken)
		rr := httptest.NewRecorder()

		h.ServeHTTP(rr, req)
		require.Equal(t, http.StatusAccepted, rr.Code)
		updated := &buildv1alpha1.ImageBuild{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(ib), updated))
		require.Equal(t, "refs/tags/v1.2.3", updated.Status.OnPush.Pending[0].Ref)
		require.Equal(t, "abc", updated.Status.OnPush.Pending[0].CommitSHA)
		firstReceivedAt := updated.Status.OnPush.Pending[0].ReceivedAt

		double := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewBufferString(payload))
		double.Header.Set(gitlabEventHeader, gitlabPushHook)
		double.Header.Set(gitlabAuthHeader, fakeToken)
		h.ServeHTTP(httptest.NewRecorder(), double)
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(ib), updated))
		require.Equal(t, firstReceivedAt, updated.Status.OnPush.Pending[0].ReceivedAt)
	})

	t.Run("accepts authenticated GitHub release tag", func(t *testing.T) {
		ib := newOnPushImageBuild(githubRepoURL)
		ib.Spec.Output = buildv1alpha1.ImageBuildOutput{Image: gitlabRepoImage}
		secret := []byte("s3cr3t")
		c := newClient(t,
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: webhookSecretName, Namespace: ib.Namespace}, Data: map[string][]byte{webhookSecretKey: secret}},
			ib,
		)
		body := []byte(`{"ref":"refs/tags/v1.2.3","after":"abc","repository":{"clone_url":"` + githubRepoURL + `"}}`)
		rr := httptest.NewRecorder()
		(&Handler{Client: c}).ServeHTTP(rr, newGitHubPushRequest(body, secret))
		require.Equal(t, http.StatusAccepted, rr.Code)
		updated := &buildv1alpha1.ImageBuild{}
		require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(ib), updated))
		require.Equal(t, "refs/tags/v1.2.3", updated.Status.OnPush.Pending[0].Ref)
		require.Equal(t, "abc", updated.Status.OnPush.Pending[0].CommitSHA)
	})
}

func TestRepoIdentity(t *testing.T) {
	t.Run("repo identity matches normalized URL when remote does not parse as vcs", func(t *testing.T) {
		remoteURL := "foo"
		require.Equal(t, normalizeRepoURL(remoteURL), repoIdentity(remoteURL))
	})
}

func TestPushQueuePreservesOrderAndDeduplicatesRecentEvents(t *testing.T) {
	ctx := context.Background()
	ib := newOnPushImageBuild(gitlabRepoURL)
	c := newClient(t, ib)
	h := &Handler{Client: c}
	events := []*pushEvent{
		{ref: refHeadsMain, commitSHA: "first"},
		{ref: refHeadsMain, commitSHA: "second"},
	}
	for _, event := range events {
		require.NoError(t, h.patchOnPushStatus(ctx, ib, event, metav1.Now()))
	}
	require.NoError(t, h.patchOnPushStatus(ctx, ib, events[0], metav1.Now()))
	updated := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), updated))
	require.Len(t, updated.Status.OnPush.Pending, 2)
	require.Equal(t, "first", updated.Status.OnPush.Pending[0].CommitSHA)
	require.Equal(t, "second", updated.Status.OnPush.Pending[1].CommitSHA)

	updated.Status.OnPush.Pending = updated.Status.OnPush.Pending[1:]
	updated.Status.OnPush.Completed = []buildv1alpha1.ImageBuildOnPushEventKey{{Ref: refHeadsMain, CommitSHA: "first"}}
	require.NoError(t, c.Status().Update(ctx, updated))
	require.NoError(t, h.patchOnPushStatus(ctx, ib, events[0], metav1.Now()))
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), updated))
	require.Len(t, updated.Status.OnPush.Pending, 1)
	require.Equal(t, "second", updated.Status.OnPush.Pending[0].CommitSHA)
}

func TestMatchesRefRejectsInvalidTagsAndUnmatchedRefs(t *testing.T) {
	ib := newOnPushImageBuild(gitlabRepoURL)
	valid := func(ref, commit string) bool {
		return matchesRef(*ib, &pushEvent{ref: ref, commitSHA: commit})
	}
	require.True(t, valid(refHeadsMain, "abc"))
	require.True(t, valid("refs/tags/v1.2.3", "abc"))
	require.False(t, valid("refs/heads/develop", "abc"))
	require.False(t, valid("refs/tags/bad/tag", "abc"))
	require.False(t, valid("refs/tags/v1.2.3", ""))

	ib.Spec.Output.Image = "registry.example.com/team/app"
	require.False(t, valid(refHeadsMain, "abc"))
}

func TestWebhookFullQueueDoesNotChangePendingState(t *testing.T) {
	ctx := context.Background()
	ib := newOnPushImageBuild(gitlabRepoURL)
	ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{}
	for i := 0; i < buildv1alpha1.MaxPendingOnPushEvents; i++ {
		ib.Status.OnPush.Pending = append(ib.Status.OnPush.Pending, buildv1alpha1.ImageBuildOnPushEvent{
			Ref: refHeadsMain, CommitSHA: fmt.Sprintf("queued-%d", i),
		})
	}
	c := newClient(t, ib)
	h := &Handler{Client: c}
	require.ErrorIs(t, h.patchOnPushStatus(ctx, ib, &pushEvent{ref: refHeadsMain, commitSHA: "overflow"}, metav1.Now()), errPushQueueFull)
	updated := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), updated))
	require.Len(t, updated.Status.OnPush.Pending, buildv1alpha1.MaxPendingOnPushEvents)
	require.Equal(t, "queued-0", updated.Status.OnPush.Pending[0].CommitSHA)
	require.Equal(t, "queued-99", updated.Status.OnPush.Pending[len(updated.Status.OnPush.Pending)-1].CommitSHA)
}

func TestDuplicatePushWhileBuildIsActiveIsNotQueued(t *testing.T) {
	ctx := context.Background()
	ib := newOnPushImageBuild(gitlabRepoURL)
	ib.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{
		Pending:               []buildv1alpha1.ImageBuildOnPushEvent{{Ref: refHeadsMain, CommitSHA: activeCommitSHA}},
		LastTriggeredBuildRun: &buildv1alpha1.ImageBuildOnPushLastTriggered{Ref: refHeadsMain, CommitSHA: activeCommitSHA},
	}
	c := newClient(t, ib)
	h := &Handler{Client: c}
	require.NoError(t, h.patchOnPushStatus(ctx, ib, &pushEvent{ref: refHeadsMain, commitSHA: activeCommitSHA}, metav1.Now()))
	updated := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ib), updated))
	require.Len(t, updated.Status.OnPush.Pending, 1)
}

func TestWebhookQueueFullRetriesAfterPartialAcceptance(t *testing.T) {
	full := newOnPushImageBuild(gitlabRepoURL)
	open := full.DeepCopy()
	open.Name = "open"
	full.Status.OnPush = &buildv1alpha1.ImageBuildOnPushStatus{}
	for i := 0; i < buildv1alpha1.MaxPendingOnPushEvents; i++ {
		full.Status.OnPush.Pending = append(full.Status.OnPush.Pending, buildv1alpha1.ImageBuildOnPushEvent{
			Ref: refHeadsMain, CommitSHA: fmt.Sprintf("queued-%d", i),
		})
	}
	c := newClient(t,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: webhookSecretName, Namespace: full.Namespace}, Data: map[string][]byte{webhookSecretKey: []byte(fakeToken)}},
		full,
		open,
	)
	h := &Handler{Client: c}
	ctx := context.Background()
	send := func() int {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, WebhookPath, bytes.NewBufferString(gitlabPushPayload(gitlabRepoURL)))
		req.Header.Set(gitlabEventHeader, gitlabPushHook)
		req.Header.Set(gitlabAuthHeader, fakeToken)
		response := httptest.NewRecorder()
		h.ServeHTTP(response, req)
		return response.Code
	}
	require.Equal(t, http.StatusServiceUnavailable, send())
	updatedOpen := &buildv1alpha1.ImageBuild{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(open), updatedOpen))
	require.Len(t, updatedOpen.Status.OnPush.Pending, 1)
	require.Equal(t, http.StatusServiceUnavailable, send())
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(open), updatedOpen))
	require.Len(t, updatedOpen.Status.OnPush.Pending, 1, "retry must not duplicate the event already accepted by another ImageBuild")
}

func newGitHubPushRequest(body, secret []byte) *http.Request {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, WebhookPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(github.EventTypeHeader, "push")
	req.Header.Set(github.SHA256SignatureHeader, sig)
	return req
}

func gitlabPushPayload(repoURL string) string {
	return fmt.Sprintf(`{"ref":"%s","after":"abc","project":{"git_http_url":"%s"}}`, refHeadsMain, repoURL)
}

func newClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, buildv1alpha1.AddToScheme(s))
	require.NoError(t, shipwright.AddToScheme(s))
	return fake.NewClientBuilder().
		WithScheme(s).
		WithStatusSubresource(&buildv1alpha1.ImageBuild{}).
		WithObjects(objs...).
		Build()
}

func newOnPushImageBuild(url string) *buildv1alpha1.ImageBuild {
	return &buildv1alpha1.ImageBuild{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ib",
			Namespace: "ns",
			Labels:    map[string]string{buildv1alpha1.LabelKeyOnPushEnabled: "true"},
		},
		Spec: buildv1alpha1.ImageBuildSpec{
			OnPush: &buildv1alpha1.ImageBuildOnPush{
				WebhookSecretRef: corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: webhookSecretName},
					Key:                  webhookSecretKey,
				},
			},
			Source:    buildv1alpha1.ImageBuildSource{Type: buildv1alpha1.ImageBuildSourceTypeGit, Git: buildv1alpha1.ImageBuildGitSource{URL: url, Revision: revisionMain}},
			BuildFile: buildv1alpha1.ImageBuildFile{Mode: buildv1alpha1.ImageBuildFileModeAbsent},
			Output:    buildv1alpha1.ImageBuildOutput{Image: "registry.example.com/team/app:v1"},
			Rebuild:   &buildv1alpha1.ImageBuildRebuild{Mode: buildv1alpha1.ImageBuildRebuildModeOnPush},
		},
	}
}

type listErrorClient struct {
	client.Client
	err error
}

func (c *listErrorClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.err
}

type statusPatchErrorClient struct {
	client.Client
	err error
}

func (c *statusPatchErrorClient) Status() client.SubResourceWriter {
	return &statusPatchErrorWriter{SubResourceWriter: c.Client.Status(), err: c.err}
}

type statusPatchErrorWriter struct {
	client.SubResourceWriter
	err error
}

func (w *statusPatchErrorWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	return w.err
}
