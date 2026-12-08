# Git webhook user guide (OnPush)

Use this guide to configure GitHub or GitLab webhooks to trigger `ImageBuild`
rebuilds on push events.

## Prerequisites

- Operator deployed with `onPush.enabled=true`.
- Webhook endpoint reachable over HTTPS.
- A Git repository you control (GitHub or GitLab).

## Webhook URL

The operator exposes `/webhooks/git` via the git webhook service.

Use the public HTTPS URL for that service when configuring your Git provider.

## Configure GitHub / GitLab webhook

- **Payload URL**: the externally reachable HTTPS route for the webhook
- **Content type**: `application/json`
- **Secret**: same value as `webhookSecretRef`
- **Events**: push events only
- **SSL/TLS**: use a valid certificate in production

## Create the webhook secret

Create a Kubernetes Secret that stores the webhook token from your Git provider.
This Secret must be referenced by your `ImageBuild` via
`spec.onPush.webhookSecretRef`.

```bash
kubectl create secret generic git-webhook-secret \
  --from-literal=token=<your-webhook-secret> \
  -n <imagebuild-namespace>
```

Reference the Secret from your `ImageBuild`:

```yaml
apiVersion: build.dana.io/v1alpha1
kind: ImageBuild
metadata:
  name: my-app-build
  namespace: <imagebuild-namespace>
spec:
  rebuild:
    mode: OnPush
  onPush:
    webhookSecretRef:
      name: git-webhook-secret
      key: token
  # ... other fields
```

## Expected outcome

Authenticated pushes to the configured repository trigger a build when the ref
matches the configured source branch and repository. The build uses the revision configured
in `spec.source.git.revision`; the webhook commit SHA identifies duplicate
deliveries and selects the output image tag. For example, a push of commit
`abc123...` publishes to `<spec.output.image>:abc123...`. Use the
`build.dana.io/rebuild-request` annotation to request a build under a chosen
output tag.

The handler keeps the latest pending push event. The controller waits for a
10-second debounce period and enforces a 30-second minimum interval between
webhook-triggered builds. It ignores a push when its commit SHA matches the
last triggered build. Provider webhook builds use the pushed commit SHA as the
output tag. The tag-valued rebuild annotation is a mutually exclusive trigger
mode, and accepted rebuild requests are queued while a build is active.

