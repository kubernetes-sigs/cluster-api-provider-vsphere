# Development

## Using Tilt for rapid iteration

Follow the instructions to use [Tilt with Cluster API](https://cluster-api.sigs.k8s.io/developer/core/tilt.html)

For example, given a directory layout of

``` shell
~/capi-dev
  +
  |
  +-+ cluster-api
  |
  +-+ cluster-api-provider-vsphere
```

your `~/capi-dev/cluster-api/tilt-settings.json` should include `VSPHERE_USERNAME`
and `VSPHERE_PASSWORD` in `kustomize_substitutions`:

``` json
  "allowed_contexts": [
    "kind-kind"
  ],
  "default_registry": "gcr.io/my-project-123",
  "provider_repos": [
    "../cluster-api-provider-vsphere"
  ],
  "enable_providers": [
    "vsphere",
    "kubeadm-bootstrap",
    "kubeadm-control-plane"
  ],
  "kustomize_substitutions": {
    "VSPHERE_USERNAME": "administrator@vsphere.local",
    "VSPHERE_PASSWORD": "admin!23",
  }
```

## Developing in conjunction with clusterctl

If you want to use clusterctl with development work, or when working from main,
you will need the following:

* jq
* kind
* Docker
* An OCI registry or Google Cloud project with GCR enabled

### Configuration

If you are using Google Cloud, and have installed gcloud and set up Docker
authentication, there is no more for you to do.

Otherwise, set the `REGISTRY` environment variable to the OCI repository
you want test images uploaded to.

The following environment variables are supported for configuration:

```shell
export VERSION ?= $(shell cat clusterctl-settings.json | jq .config.nextVersion -r)
export PULL_POLICY ?= Always
export IMAGE_NAME ?= cluster-api-vsphere-controller
export REGISTRY ?= gcr.io/$(shell gcloud config get-value project)
export CONTROLLER_IMG ?= $(REGISTRY)/$(IMAGE_NAME)
export TAG ?= dev
export ARCH ?= $(shell go env GOARCH)
```

### Building images

The following make targets build and push a test image to your repository:

``` shell
make docker-build DOCKER_BUILD_MODIFY_MANIFESTS=false
make docker-push-all ALL_ARCH=$(go env GOARCH)
```

### Generating clusterctl overrides

Overrides need to be placed in `~/.cluster-api/overrides/infrastructure-vsphere/{version}`

Running the following re-generates the manifests for you and copies them over:

``` shell
mkdir -p "~/.cluster-api/overrides/infrastructure-vsphere/$(cat clusterctl-settings.json | jq .config.nextVersion -r)"
make manifest-modification REGISTRY=$(REGISTRY) RELEASE_TAG=$(TAG) PULL_POLICY=Always
make release-manifests STAGE=dev MANIFEST_DIR="~/.cluster-api/overrides/infrastructure-vsphere/$(cat clusterctl-settings.json | jq .config.nextVersion -r)"
```

For development purposes, if you are using a `major.minor.x` version (see env variable VERSION) which is not present in the `metadata.yml`, include this version entry along with the API contract in the file.

### Using dev manifests

After publishing your test image and generating the manifests, you can use
`clusterctl`, as per the getting-started instructions.

#### Using custom cluster-templates  

In order to generate a custom `custom-template.yaml`, run `make generate-flavors`.  
This command will generate all flavors in the `templates` directory.
To create this custom cluster, use `clusterctl generate cluster --from="<cluster_template_path>" <cluster_name>`  

## Linting

The repository uses [golangci-lint](https://golangci-lint.run/). The configuration is in `.golangci.yml`, and the
linter version is pinned in `.github/workflows/pr-golangci-lint.yaml`. Run the linters on all Go modules with:

``` shell
make lint
```

To let the linters apply fixes where they support it, run:

``` shell
make lint-fix
```

The API types in `api/` are also checked with kube-api-linter, using `.golangci-kal.yml`:

``` shell
make lint-api
make lint-api-fix
```

Imports are formatted by `gci` in three groups, separated by a blank line: standard library, third-party packages,
and packages with the prefix `sigs.k8s.io/cluster-api-provider-vsphere`. Generated files (`zz_generated.*`) and
`*_conversion.go` files are excluded.

## API conversions

CAPV serves `v1beta1` and `v1beta2` of its govmomi and supervisor APIs (`api/govmomi`, `api/supervisor`).
`v1beta2` is the hub (storage) version, and `v1beta1` is converted to and from it.

* The generated conversion functions are in `api/*/v1beta1/zz_generated.conversion.go`. Do not edit them by hand.
  Regenerate them with `make generate-go-conversions`, or run everything with `make generate`.
* Information that `v1beta1` cannot represent is handled by hand-written code in `internal/webhooks/conversion`
  (govmomi API) and `internal/webhooks/vmware/conversion` (supervisor API). It uses Cluster API's
  [`util/conversion`](https://pkg.go.dev/sigs.k8s.io/cluster-api/util/conversion) package:
  `MarshalDataUnsafeNoCopy` stores the hub object on the `v1beta1` object when converting from hub to `v1beta1`,
  and `UnmarshalData` restores it when converting from `v1beta1` to hub.
* After changing API types, run the conversion fuzz tests:

``` shell
go test ./internal/webhooks/conversion/... ./internal/webhooks/vmware/conversion/... ./pkg/conversion/... -run TestFuzzyConversion
```

## Testing e2e

See the [e2e docs](../test/e2e/README.md)
