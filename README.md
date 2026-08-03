# tfspiegel

`tfspiegel` is a client that implements the Terraform network provider mirror protocol. I wrote it because I felt that `terraform providers mirror` was not flexible enough and I wanted to be able to mirror provider versions without needing to reference actual Terraform provider configurations.

## Current features

* mirror to S3 (either AWS or S3-like such as Minio/Ceph) or local filesystem
* mirror complex semantic version ranges (ranges are specified using [blang/semver](https://github.com/blang/semver#ranges) syntax)
* only mirror what needs to be mirrored, i.e. missing file or wrong checksum
* attempt to loop and re-mirror providers on a set interval without needing to be run from cron

## Upcoming features

* mirror to Artifactory
* proper tests
* proper release process
* clean up user UX
* fix some error handling issues
* example Kubernetes manifests

## Usage

* build with `make`
* use `config.yaml.example` as a model for how to set it up
* if using S3 storage, all authentication/region variables are expected to be provided via normal AWSCLI environment variables
* configure `.terraformrc` according to the [Hashicorp documentation](https://www.terraform.io/cli/config/config-file)

**IMPORTANT:** Terraform mandates the use of HTTPS for the network provider mirror.

## Storage layout

For each mirrored provider, `tfspiegel` writes the following under `<hostname>/<owner>/<name>/`:

| File | Purpose |
| --- | --- |
| `terraform-provider-<name>_<version>_<os>_<arch>.zip` | the provider archive |
| `<version>.json` | mirror protocol document listing the archives for one version |
| `index.json` | mirror protocol document listing the versions available to Terraform |
| `.tfspiegel-manifest.json` | `tfspiegel`'s own record of what it holds |

`index.json` and `.tfspiegel-manifest.json` deliberately disagree. A version is only advertised in `index.json` once every configured OS/arch for it has been mirrored, because Terraform picks a version from the index before it discovers that its own platform is missing. The manifest tracks every archive actually present, so the platforms that did download are not fetched again on the next run.

Mirrors created before the manifest existed are read from `index.json` (and, for S3, `.etag-map.json`) on the first run and gain a manifest when that run writes its catalog.

### S3 permissions

`s3:ListBucket`, `s3:GetObject` and `s3:PutObject` are required. `s3:DeleteObject` is optional: without it, `<version>.json` files for versions that are no longer published are left behind rather than cleaned up, which is logged but does not fail the run.