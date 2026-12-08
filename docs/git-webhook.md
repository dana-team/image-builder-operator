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

Authenticated pushes to the configured repository trigger builds when the ref
matches the configured source branch or is a Git tag with a valid container
image tag. Branch builds use the event commit and publish to the tag in
`spec.output.image`; Git tag builds use the event commit and publish under the
Git tag in the same repository. Either trigger may target the configured tag,
and registry policy decides whether it can be replaced.

Duplicate deliveries for the same ref and commit are ignored while queued,
building, or among the 100 most recently completed events. Distinct events are
queued in arrival order. Each `ImageBuild` holds up to 100 pending events; when
full, the endpoint returns HTTP 503 so the provider retries.

