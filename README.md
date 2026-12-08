# image-builder-operator

Kubernetes operator for building container images from source code.
It simplifies builds from source for developers, and lets them build their
source without cluster-scope RBAC by encapsulating cluster-level resource
management for platform administrators.

## Prerequisites

- Kubernetes cluster (v1.28+)
- [Tekton Pipelines](https://tekton.dev/) (v0.68.0)
- [Shipwright Build](https://shipwright.io/) (v0.17.0)
- [cert-manager](https://cert-manager.io/) (v1.16.2)

## Quick Start

### Install prerequisites

```bash
make prereq
```

### Deploy the operator

**Using Helm (recommended):**

```bash
helm install image-builder-operator \
  oci://ghcr.io/dana-team/helm-charts/image-builder-operator \
  --version <version> \
  --create-namespace \
  --namespace image-builder-operator-system
```

> Replace `<version>` with the desired chart version.

**Using kubectl:**

```bash
# Install CRDs
make install

# Deploy operator
make deploy IMG=ghcr.io/dana-team/image-builder-operator:main
```

### Create an ImageBuildPolicy

**Note:** If you installed via Helm with default values, an ImageBuildPolicy is already created.

Otherwise, create one manually:

```bash
kubectl apply -f - <<EOF
apiVersion: build.dana.io/v1alpha1
kind: ImageBuildPolicy
metadata:
  name: default
spec:
  clusterBuildStrategy:
    buildFile:
      present: buildah-strategy-managed-push
      absent: buildpacks-v3
  retention:
    succeededLimit: 10
EOF
```

### Create your first build

```bash
kubectl apply -f config/samples/build_v1alpha1_imagebuild.yaml
```

### Check build status

```bash
kubectl get imagebuild imagebuild-sample -o yaml
```

## Usage

### Basic ImageBuild

```yaml
apiVersion: build.dana.io/v1alpha1
kind: ImageBuild
metadata:
  name: my-app
  namespace: default
spec:
  buildFile:
    mode: Present
  source:
    type: Git
    git:
      url: https://github.com/myorg/my-app.git
      revision: main
  output:
    image: docker.io/myorg/my-app:latest
    pushSecret:
      name: registry-credentials
  retention:
    failedLimit: 5
```

### Output tags

`spec.output.image` must include a writable default tag, such as
`registry.example.com/team/app:dev`. Spec changes and configured-branch pushes
publish to that tag. Release-tag pushes publish the tagged commit under the Git
tag in the same repository. An on-demand rebuild annotation value selects a
tag; an empty value uses the configured tag. Trigger-selected tags do not change
`spec.output.image`.

All triggers may target the same tag. When registry policy permits replacement,
the last successful publish determines what that tag resolves to. Use registry
immutability or deploy by digest when a release artifact must remain fixed.

### Request an on-demand rebuild

Add the `build.dana.io/rebuild-request` annotation to an `ImageBuild`. Each new
annotation value requests one build using the currently configured Git source
and build settings. The controller removes the annotation after recording the
request, so another request can be submitted while a build is running.

Use a valid container image tag as the annotation value. The build uses the
configured Git revision and publishes to that tag; it does not look up a Git
tag with the same name. Leave the annotation value empty to publish to the
configured output tag:

```bash
kubectl annotate imagebuild my-app \
  build.dana.io/rebuild-request=request-1 --overwrite
```

Requests can rebuild an existing tag; the registry may reject the publish if
that tag is immutable. Invalid tags are rejected without starting a build.

### Automatic rebuilds on commit

See [Git webhook user guide](docs/git-webhook.md) for Git provider webhook setup.

## Development

### Prerequisites

- Go 1.24+
- Docker or Podman
- kubectl
- kind (for local testing)

### Running locally

```bash
# Install dependencies
make manifests generate fmt vet

# Run unit tests
make test

# Run e2e tests (creates local kind cluster)
make test-e2e

# Run the operator locally
make run
```

### Build and push image

```bash
make docker-build docker-push IMG=myregistry/image-builder-operator:tag
```

## License

Apache License 2.0 - see [LICENSE](LICENSE) for details.
