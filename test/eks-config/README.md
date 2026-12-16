# EKS Test Environment — MarkLogic Kubernetes Operator

## Overview

This directory contains configuration and setup tooling for the persistent EKS
cluster (`jenkins-kube-ninjas`) used to run end-to-end tests of the MarkLogic
Kubernetes Operator on AWS EKS.

| File | Purpose |
|---|---|
| `cluster-config.yaml` | eksctl ClusterConfig — declarative cluster definition |
| `setup-eks.sh` | Idempotent one-time bootstrap script |
| `check_boundary.py` | Read-only checks between installations |
| `inventory/` | Read-only counts of objects left behind when test namespaces disappear |
| `check_report.py` | Run gotestsum and check Go events against JUnit for all Jenkins Go suites |
| `plan_test.groovy`, `test_boundary.py`, `test_deploy.py`, `test_image.py`, `test_report.py` | Offline regression tests |

---

## Cluster Details

| Property | Value |
|---|---|
| **Cluster name** | `jenkins-kube-ninjas` |
| **AWS Region** | `us-west-1` |
| **AWS Account** | set via `AWS_ACCOUNT_ID` environment variable |
| **Node group** | `ml-worker` |
| **Instance type** | `r5.2xlarge` |
| **Node OS** | Amazon Linux 2023 (AL2023) |
| **Min nodes** | 0 (scaled down when idle) |
| **Max nodes** | 6 |
| **Workers** | 3 at initial creation, 4 by default in Jenkins |
| **Bootstrap template version** | 1.35 (check the live version before release validation) |

---

## ECR Repositories

All images are stored in ECR in account `$AWS_ACCOUNT_ID` / region `us-west-1`.

| Repository | Purpose |
|---|---|
| `jenkins-kube-ninjas/marklogic-server-ubi` | MarkLogic server image (root) |
| `jenkins-kube-ninjas/marklogic-server-ubi-rootless` | MarkLogic server image (rootless) |
| `jenkins-kube-ninjas/marklogic-kubernetes-operator` | Operator image built by CI |

Full URI prefix: `${AWS_ACCOUNT_ID}.dkr.ecr.us-west-1.amazonaws.com`

---

## Prerequisites

The following tools must be available on the Jenkins agent (`cld-kubernetes`):

- `aws` CLI v2
- `eksctl` >= 0.190
- `kubectl`
- `helm` v3 or v4 (release listing tested with 3.14.4 and 4.2.3)
- `python3` 3.6 or later (standard library only, for preflight, cleanup checks and JUnit validation)
- `docker`
- `jq`
- `go` (for building the operator and the EKS inventory check)

The Kubernetes identity used for preflight needs cluster-wide `list` permission
on Pods, PersistentVolumeClaims, PersistentVolumes, ConfigMaps and ServiceAccounts.

The Jenkins credential **`KUBE_NINJAS_OPS_AWS_JENKINS`** must have these IAM permissions:

- `eks:*` (cluster describe/update, nodegroup scaling)
- `ecr:*` (login, push, pull)
- `iam:PassRole`, `iam:CreateServiceLinkedRole`
- `elasticloadbalancing:*`
- EC2 permissions for VPC/subnet tagging

---

## One-Time Cluster Bootstrap

Run `setup-eks.sh` once when creating the cluster from scratch. The script is
idempotent — it is safe to re-run at any time.

```bash
cd test/eks-config
AWS_DEFAULT_REGION=us-west-1 \
AWS_ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text) \
CLUSTER_NAME=jenkins-kube-ninjas \
  bash setup-eks.sh
```

The script performs the following steps:

1. Validates required CLI tools
2. Creates the EKS cluster via `eksctl` using `cluster-config.yaml`
3. Creates the three ECR repositories
4. Creates the IAM policy for the AWS Load Balancer Controller (pinned to v2.8.3)
5. Creates an IAM service account for the LB controller with OIDC
6. Installs the AWS Load Balancer Controller via Helm

---

## Cost Management — Scaling Worker Nodes

The cluster control plane runs 24/7 (fixed cost). Worker nodes are scaled down
to **0** when not in use to avoid EC2 charges.

### Scale down (end of testing)

```bash
make eks-scale-down
```

or directly:

```bash
aws eks update-nodegroup-config \
  --cluster-name jenkins-kube-ninjas \
  --nodegroup-name ml-worker \
  --scaling-config minSize=0,maxSize=6,desiredSize=0 \
  --region us-west-1
```

### Scale up (before testing)

```bash
make eks-scale-up
```

or directly:

```bash
aws eks update-nodegroup-config \
  --cluster-name jenkins-kube-ninjas \
  --nodegroup-name ml-worker \
  --scaling-config minSize=0,maxSize=6,desiredSize=3 \
  --region us-west-1
```

The Jenkins pipeline (`EKS setup` stage) runs `make eks-scale-up` automatically
and waits for nodes to reach `Ready` state before proceeding with tests.

---

## ECR Image Management

### Authenticate Docker to ECR

```bash
make ecr-login
```

or directly:

```bash
aws ecr get-login-password --region us-west-1 \
  | docker login --username AWS --password-stdin \
    "$(aws sts get-caller-identity --query Account --output text).dkr.ecr.us-west-1.amazonaws.com"
```

### Build and push the operator image

```bash
make docker-build docker-push \
  IMG=$(aws sts get-caller-identity --query Account --output text).dkr.ecr.us-west-1.amazonaws.com/jenkins-kube-ninjas/marklogic-kubernetes-operator:latest
```

### Build and push the MarkLogic server image

The MarkLogic server image is built and pushed by the **Docker_CI** pipeline in
`KubeNinjas/docker/Docker_CI`. Trigger that pipeline with `PUSH_TO_ECR=true` to
push both `{version}-ubi-rootless-{dockerVersion}` and `latest-{mlMajorVersion}`
tags to ECR.

---

## Running EKS Tests via Jenkins

### Trigger a one-off EKS test run

1. Open the `KubeNinjas/marklogic-operator-kubernetes/Operator_CI` pipeline in
   Jenkins.
2. Click **Build with Parameters**.
3. Set **`E2E_RUNTIME=eks`** — Minikube shards are skipped and EKS stages run.
4. Select `E2E_INSTALL_MODE` and `E2E_SCOPE` from the table below.
5. Choose `EKS_MARKLOGIC_IMAGE_TAG` (default `latest-12`). The cluster version
   comes from EKS. The Minikube version selector does not select an EKS version.
6. Keep `PUBLISH_IMAGE=false` for validation. Setup still pushes the operator
   candidate to the test ECR registry with tag `ci-<git-revision>-<build-number>`.
   Check the actual image IDs and server version in the run evidence.

Operator 1.4.0 supports Kubernetes 1.36 or later. The provisioning example
still specifies 1.35. Check the actual control plane version printed during
setup before counting a run towards the release matrix. These jobs do not
upgrade the EKS control plane.

Use the dedicated test cluster only. Setup scales workers up, tests create
workloads and volumes, and cleanup scales the worker group to zero. Tests can
delete test namespaces and change CRD ownership. Do not use a shared
application cluster. Confirm the AWS account, worker capacity, default dynamic
storage provisioning, ECR access and cost authorization before running.

| Install mode | Scope | Suites in execution order | JUnit suffixes |
|---|---|---|---|
| fresh | cluster | Kustomize cluster | cluster |
| fresh | namespace-only | Helm namespace | namespace |
| fresh | both | Kustomize cluster, Helm namespace | cluster, namespace |
| upgrade | cluster | Helm upgrade to cluster scope | upgrade-cluster |
| upgrade | namespace-only | Helm upgrade to namespace scope | upgrade-namespace |
| upgrade | both | Cluster upgrade, namespace upgrade | upgrade-cluster, upgrade-namespace |

Each suffix produces `test/test_results/e2e-eks-<suffix>.xml`. Upgrade runs also
produce `e2e-eks-<suffix>-workloads.xml` for the E2E suite running against the
upgraded operator. Jenkins archives both files. It checks the upgrade and the
reused workload suite independently.

The Jenkins runner compares each Go test start and result with the package,
name and outcome in JUnit. It rejects missing events, failures, errors and
skipped-only reports even when gotestsum exits successfully. Each selected suite must
pass the assessments listed in `check_report.py`, including reused upgrade workloads.

* Full suites check the named TLS certificates and multi-node certificates against the
  Pod FQDNs and CA, and verify that disabled logging creates no collector or ConfigMap.
  They also require a running MarkLogic pod and the object storage checks for missing
  or invalid credentials. When a fixture is supplied, the report must also show credential
  lifecycle, rotation, detach and provider removal. Set `E2E_REQUIRE_OBJECT_STORAGE_FIXTURE=true`
  to require the fixture and both the absent-key and empty-value token clearing checks.
  A Grafana repository outage skips only the optional dashboard assessment. The startup
  log query uses a distinct job label derived from the test namespace UID.
* EKS and Jenkins full suites require successful PVC expansion in both test namespaces.
  For other local runs set `E2E_REQUIRE_VOLUME_RESIZE=true` to enforce the same check.
  Local diagnostics can skip if the default StorageClass is missing or cannot expand.
  StorageClass lookup errors and ambiguous defaults always fail.
* Full cluster runs with a recognized MarkLogic 12 or newer image tag require dynamic
  host, drain and HPA assessments. MarkLogic 11 can skip them.
* Each selected VAC suite requires both `initial-provisioning` and `primary-live-change`.
  The dedicated Istio suite checks provisioning, restart recovery, network and non-mesh behavior.
  Unselected suites provide no coverage for their respective features.

The raw JSON event stream
contains test output and is kept in a temporary directory during validation.
When using gotestsum, leave `-v` out of its Go arguments to preserve test2json
event boundaries. Plain `make` test targets keep verbose output by default.

The default upgrade source is the published 1.3.1 Helm chart. Each upgrade starts from a
separate baseline, validates the existing persistent workload and runs the
matching E2E suite against the upgraded operator. The source chart and its
operator image must be reachable. The namespace selection describes the target
scope. The upgrade runner checks the registry manifest and the deployed target
image. It does not load an image from a Minikube profile.

For Minikube upgrades, Jenkins sets `E2E_REQUIRE_UPGRADE_TARGET_IMAGE=true`.
Both scopes require the requested candidate to exist locally and to load into
the selected profile. Local diagnostic runs can still use the fallback image.
Check the running manager image ID when collecting release evidence.

Each upgrade scope renders the source and target CRDs. With no CRDs installed,
Helm uses its defaults. If both definitions remain from a previous test, the
runner requires a consistent owner, both definitions ready and empty across all
namespaces, and both specs matching the same chart. It patches only Helm
ownership metadata with UID and resource version checks. A partial pair,
unexpected schema, unknown owner or failed read stops the run.

The fresh cluster suite uses server-side apply. Helm 4 uses client-side updates
for a verified retained pair to avoid a conflict with `kubectl` over
`spec.versions`. Helm 3 already uses client-side updates. This can temporarily
restore the **1.3.1 schema** on the dedicated test cluster. Before creating
workloads, the runner checks the live baseline specs. It checks the upgraded
specs and confirms both CRD UIDs survived the upgrade. No CRD is deleted.

An interrupted upgrade can leave the baseline definitions behind. EKS fresh
deployment checks for server-side apply conflicts with a server dry run before
creating RBAC. If it stops on an old schema, inspect the retained definitions
and complete an upgrade on the isolated cluster before retrying fresh.
Do not force ownership or remove finalizers to bypass these checks.

An earlier candidate with the same chart version can have a third schema.
Even an optional Group status field changes the full spec comparison. Fresh
requires the target pair. Upgrade accepts the baseline or target pair.
Both reject any other pair. Prefer a clean, dedicated test cluster. To reuse the old
cluster, have its owner take exclusive access, back up both definitions and
verify the exact prior specs, UIDs, resource versions, field managers, Helm
ownership and absence of instances across all namespaces. Stop if any check
fails or a release is still active. After reviewing the precise difference,
the owner can dry-run and apply an in-place schema update with UID and
resource version preconditions. Stop on conflicts. Recheck both UIDs,
ownership, readiness, target specs and empty instance lists before retrying.

Upgrade cleanup records namespace UIDs at creation. A separate cleanup run
uses the UIDs from its initial inventory. Before uninstalling Helm, the runner
checks the expected release and namespace and confirms the namespace UID.
It keeps namespaces that still contain Helm release records. Namespace and
orphaned operator RBAC deletes include the observed UID and resource version.
An identity mismatch, read error or conflict fails cleanup without retrying
the deletion by name. Check the remaining resources before retrying.
The parent runner only waits for fixed-name cluster fixtures owned by the
child suite. Keep the cluster lock through cleanup because Helm uninstall
cannot atomically check the namespace UID.

- `VERIFY_ISTIO_AMBIENT=true` adds the Istio suite only for fresh cluster
  or fresh both, after the cluster tests. Its suffix is `istio`. Other
  combinations log the skip.
- `VERIFY_VAC=true` requires fresh mode, the EBS CSI driver and the VAC
  API. It creates billable gp3 volumes. With both scopes, the order is
  cluster, optional Istio, cluster VAC, namespace, namespace VAC. The extra
  suffixes are `vac` and `namespace-vac`. The test storage profiles remain
  available on the dedicated cluster between runs.
  The two cluster VAC cases share one newly created `ml-vac` namespace.
  The parent test releases it by UID after both cases. A failed fixture
  cleanup or `E2E_VAC_KEEP_RESOURCES=true` preserves the namespace and
  blocks the next installation. Review the remaining workloads and volumes
  before retrying. Helm manages the watched `ml-ns-vac` namespace separately.
- Focused selectors such as `dynamic-drain` remain Minikube-only.
  The full cluster suite includes dynamic drain and HPA scenarios.
- `E2E_TOP_LEVEL_PARALLELISM` defaults to 4 on EKS. It controls tests
  inside a suite. The two installations always run sequentially.

### Concurrent access and cleanup

Jenkins runs the offline Python tests and builds `bin/eks-test-inventory` once
before acquiring the cluster lock or binding AWS credentials. It then holds `jenkinsKubeNinjasEksCluster`
from preflight through scale-down.
Before setup, `make e2e-preflight-eks` sets up the local kubeconfig, verifies
the cluster is clean and requires zero desired and registered workers in
the target node group. If preflight fails, Jenkins stops without scaling,
pushing images or installing Istio. Check for another user or an unfinished
run before retrying.
A build interrupted while waiting for the lock cannot scale down the active
build. A build-specific kubeconfig keeps the Kubernetes clients on the same
context. The read-only `make e2e-verify-eks-clean` check runs before testing
and after each suite. It checks the EKS context ARN, operator deployments,
test namespaces, Helm releases, cluster RBAC and MarkLogic custom resources.

After these checks clear, both targets look for leftover objects even when
the namespace itself is gone. The probe requests metadata only for Pods,
PersistentVolumeClaims, ConfigMaps and ServiceAccounts. It also checks each
PersistentVolume's `spec.claimRef.namespace` against the same test namespace
rules. A volume without a claim reference does not identify a test namespace.
The probe follows pagination and reports only counts. Failed, terminating
and retained objects still count. An incomplete list or failed request stops
the handoff. Each inventory has a 40-second deadline within the 45-second
subprocess timeout. If counts persist, verify ownership and data retention with the
environment owner before retrying. The check never deletes objects or changes
finalizers. Zero counts do not confirm deletion of underlying AWS volumes.

On EKS, the cluster tests for EDNode, TLS, HAProxy, log collection, Istio,
volume resize, dynamic hosts and unsupported VAC register namespace cleanup
only after a successful create. The secure metrics test applies the same rule
to its ServiceAccount and ClusterRoleBinding. A leftover
`metrics-reader-e2e-binding` also blocks handoff. UID preconditions protect
replacement objects. A failed cleanup is reported alongside any test failure.
These tests leave finalizers intact and rely on the suite checks to confirm
teardown before the next installation.

Both preflight and upgrade cleanup explicitly request every release status
across namespaces, including pending installs, upgrades and rollbacks.
Jenkins logs the Helm version during preflight. A failed list operation stops the check.
For a conflicting operator, the check reports its Deployment namespace, name
and Helm release name when available. Zero ready replicas can mean the workers
are idle. Scaling up may restart that operator. Confirm ownership before retiring
an installation, or use a separate dedicated test cluster.

Fresh installs require either no MarkLogic CRDs or a complete, established pair
matching the current chart. On this dedicated cluster the pair must have a known
test Helm owner or the expected Kustomize field manager. Both scopes reject
unknown schemas, owners, versions, pending deletion and live instances.
The Helm handoff patches only ownership metadata with UID and resource version
checks. If the second patch fails, the first is restored only when both definitions
still match the recorded state. After a lost response or a concurrent update,
inspect both owners and managed fields before retrying. Never force a takeover.

The fresh cluster suite checks the CRDs and their instances through the Kubernetes API
before deploying and before removing the operator. A terminating definition, remaining
instances or a failed query blocks teardown until resolved. The suite records the UIDs
of its namespace and each exclusively created ClusterRole and ClusterRoleBinding.
It checks the namespace, RBAC and CRDs again after creating the RBAC and
before running kubectl apply. If a create response was lost or lacked a UID,
the suite leaves the unverified object for inspection and reports the error.
Even if deployment fails partway through, cleanup verifies the install marker
and uses UID and resource version preconditions before deleting confirmed RBAC.
It leaves empty CRDs in place for the
fresh Helm suite, which checks both definitions and uses resource versions when setting
release metadata. If a deployment fails partway through, inspect the remaining RBAC and
confirm ownership before removing anything. If teardown takes more than five minutes,
inspect the reported resources before retrying. A read error or dirty cluster
blocks the next install. An ordinary test failure still fails the build, but
subsequent suites may run once cleanup is confirmed.

Jenkins allows 120 minutes for cluster tests, 60 for namespace or Istio,
90 per VAC suite, and 150/90 for cluster/namespace upgrades. The overall
budget includes setup and checks. Scale-down has its own 45-minute timeout, including the initial ACTIVE waiter,
the scale request and up to 20 minutes for the desired and registered worker
counts to reach zero. The job logs both counts while it waits. A controller
outage or a terminated agent may interrupt cleanup. Verify node group, ASG,
instances, volumes and load balancers before recovering an interrupted run.
Inspect EKS nodes and remaining volumes if cleanup fails. If setup and cleanup both
fail, Jenkins reports the original error and logs the cleanup failure separately.

### Offline checks

From the repository root with Python 3 and Groovy 3 on a compatible JDK:

```bash
python3 -B -m unittest discover -s test/eks-config -p 'test_*.py'
groovy test/eks-config/plan_test.groovy
go test ./test/eks-config/inventory
go test ./test/utils -run '^Test(CheckManagerImage|Helm.*|ResizePreflight|EKS.*|VAC.*|CreateTestFixture.*)$'
make test-upgrade-runner
```

Jenkins runs the isolated upgrade runner checks in the unit stage and archives
`upgrade-runner.xml`. The Python checks run before the EKS lock or in the
Minikube unit stage. The GitHub Actions EKS pipeline plan workflow runs the Groovy
harness with stubbed Jenkins steps on pipeline changes. If Helm is installed, the Python tests
also validate the list flags with `helm list --help`. These checks do not start a job,
access AWS or replace live EKS validation.

### Nightly scheduled run

The develop branch keeps its 05:30 UTC EKS schedule with fresh cluster scope,
`EKS_MARKLOGIC_IMAGE_TAG=latest-12`, Istio enabled and VAC disabled.

---

## Replicating to a New AWS Account

If the cluster needs to be recreated in a different account:

1. Update `EKS_REGION`, `AWS_ACCOUNT_ID`, and `CLUSTER_NAME` in `Makefile` or
   via environment variables.
2. Update the `KUBE_NINJAS_OPS_AWS_JENKINS` Jenkins credential.
3. Re-run `setup-eks.sh`.
4. Verify the ECR repository and region used by `withEksCredentials` in the Jenkinsfile.

---

## Upgrading Kubernetes Version

When the cluster control plane is upgraded to a new Kubernetes minor version (e.g., 1.34 → 1.35),
the EKS managed add-ons and the worker node AMI both change. Follow these steps:

### 1. Update `cluster-config.yaml`

Change `version:` in `cluster-config.yaml` to the new Kubernetes version.

### 2. Upgrade the control plane

```bash
eksctl upgrade cluster --name jenkins-kube-ninjas --version 1.35 --region us-west-1 --approve
```

### 3. Upgrade EKS managed add-ons

Upgrade each managed add-on to the version compatible with the new K8s release:

```bash
# List current add-ons and recommended versions
aws eks describe-addon-versions --kubernetes-version 1.35 --region us-west-1 \
  --query "addons[*].{name:addonName,default:addonVersions[?defaultVersion==\`true\`].addonVersion|[0]}" \
  --output table
```

### 4. Install the Amazon EKS Pod Identity Agent (required for K8s 1.34+)

> **Note (K8s 1.35):** The following add-ons were upgraded to their default 1.35-compatible versions:
> `coredns` → `v1.13.2-eksbuild.3`, `kube-proxy` → `v1.35.0-eksbuild.2`,
> `vpc-cni` → `v1.21.1-eksbuild.1`, `aws-ebs-csi-driver` → `v1.57.1-eksbuild.1`,
> `eks-pod-identity-agent` → `v1.3.10-eksbuild.2`.

Starting with the K8s 1.34 AMI (AL2023 + containerd 2.x), the `vpc-cni` add-on's
`aws-k8s-agent` subprocess fetches IAM credentials via the **EKS Pod Identity Agent**
running on each node at `169.254.170.23:80`. Without this agent, `ipamd` hangs
indefinitely during startup and nodes never reach `Ready` state.

Install the add-on once per cluster (idempotent):

```bash
aws eks create-addon \
  --cluster-name jenkins-kube-ninjas \
  --addon-name eks-pod-identity-agent \
  --region us-west-1
```

Or check/update it:

```bash
aws eks describe-addon --cluster-name jenkins-kube-ninjas \
  --addon-name eks-pod-identity-agent --region us-west-1 --query "{status:addon.status,version:addon.addonVersion}"
```

> **Symptom without this agent:** after `make eks-scale-up`, nodes join the cluster
> but never leave `NotReady` state. The `aws-node` pod shows `1/2 Running` with
> `CrashLoopBackOff`. In the ipamd log (`/var/log/aws-routed-eni/ipamd.log` on the
> node) the last line is `"Found IPv4 addresses associated with interface"` and the
> `aws-k8s-agent` subprocess has an open TCP connection in `SYN-SENT` state to
> `169.254.170.23:80`. Fix: install the add-on above.

### 5. Replace worker nodes

```bash
eksctl upgrade nodegroup --cluster jenkins-kube-ninjas --name ml-worker \
  --kubernetes-version 1.35 --region us-west-1
```

Or scale the nodegroup to 0 and back to 3 — EKS will launch nodes with the new AMI.

---

## Teardown (Cluster Deletion)

```bash
# Full cluster deletion — use with caution!
eksctl delete cluster \
  --name jenkins-kube-ninjas \
  --region us-west-1
```

This also deletes all associated VPC resources, IAM roles, and the OIDC provider.
