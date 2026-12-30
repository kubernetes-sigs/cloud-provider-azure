# Cluster API templates
<!-- Temporary validation of the standalone CCM presubmit. -->

Cluster templates and cloud configs used to create [CAPZ](https://github.com/kubernetes-sigs/cluster-api-provider-azure)
clusters for testing cloud-provider-azure.

Most of these files are consumed from other repositories through their raw URLs
on the `master` branch, so renaming, moving or deleting one takes effect there
as soon as it merges.

## Templates used by Prow jobs

The jobs are defined in [kubernetes/test-infra](https://github.com/kubernetes/test-infra/tree/master/config/jobs/kubernetes-sigs/cloud-provider-azure)
and select a template with `CLUSTER_TEMPLATE`.

CI templates install Kubernetes from CI builds (`CI_VERSION`). Those builds are
no longer produced for older (LTS) Kubernetes versions, so jobs for these
versions need the non-CI templates, which install a released
`KUBERNETES_VERSION`. The two variants look similar but are not
interchangeable.

| Scenario | Non-CI template (LTS versions) | CI template (newer versions and `master`) |
|---|---|---|
| MachineDeployment (non-VMSS) | `cluster-template-prow.yaml` | None here |
| MachineDeployment (non-VMSS), dual-stack | `cluster-template-prow-dual-stack.yaml` | None here |
| MachineDeployment (non-VMSS), IPv6 | `cluster-template-prow-ipv6.yaml` | None here |
| VMSS | `cluster-template-prow-machine-pool.yaml` | `linux-vmss-ci-version-oot-credential-provider.yaml` |
| VMSS, dual-stack | `cluster-template-prow-dual-stack-mp-lts.yaml` | `cluster-template-prow-dual-stack-mp.yaml` |
| VMSS, IPv6 | `cluster-template-prow-ipv6-mp-lts.yaml` | `cluster-template-prow-ipv6-mp.yaml` |
| VMSS, multiple standard load balancers | `linux-vmss-no-win-oot-credential-provider.yaml` | `linux-vmss-ci-no-win-oot-credential-provider.yaml` |

## Files not used by Prow jobs

These have no reference in test-infra but are still needed:

| File | Used by |
|---|---|
| `vmss-multi-nodepool.yaml` | Default template of `make deploy-workload-cluster`, for deploying a cluster manually. Not covered by CI. |
| `cloud-config-vmss-short-cache-ttl.json` | `hack/create-custom-cloud-provider-config.sh` in the CAPZ repository. |
| `../azure.json` | `hack/test_k8s_e2e.sh` and `hack/test_k8s_e2e_capz.sh`. |

## Cloud configs used by Prow jobs

| File | Used for |
|---|---|
| `cloud-config-vmss-default.json` | IP-based load balancer, shared health probe and VMSS Flex jobs |
| `cloud-config-vmss-multi-slb.json` | Multiple standard load balancer jobs |
| `cloud-config-standalone.json` | Standalone VM E2E tests with `vmType` set to `standard` |

## Adding or removing a file

- When adding a file, add it to the tables above.
- Before removing a file, check that nothing uses it in this repository or in
  checkouts of kubernetes/test-infra and kubernetes-sigs/cluster-api-provider-azure:

  ```shell
  git grep -n -F "<file name>"
  ```
