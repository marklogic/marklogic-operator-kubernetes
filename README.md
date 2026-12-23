# MarkLogic Operator for Kubernetes

## Introduction

The MarkLogic Operator for Kubernetes is an operator that allows you to deploy and manage MarkLogic clusters on Kubernetes. It provides a declarative way to define and manage MarkLogic resources. For detailed documentation, please refer to [MarkLogic Operator for Kubernetes](https://docs.progress.com/bundle/marklogic-server-on-kubernetes).

## Getting Started

### Prerequisites

[Helm](https://helm.sh/docs/intro/install/) v3.0.0 or later and [Kubectl](https://kubernetes.io/docs/tasks/tools/) v1.36 or same as your Kubernetes version must be installed locally in order to use MarkLogic operator helm chart.

### Kubernetes Version

This operator supports Kubernetes 1.36 or later.

VolumeAttributesClass (VAC) requires **Kubernetes 1.34 or later** for GA support;
see [Change Disk Performance](#change-disk-performance).

### MarkLogic Version

This operator supports MarkLogic 11.1 or later.

### Operator Scope Options

The MarkLogic Operator can be deployed in two modes:

- **Cluster-Scoped (Default)**: Watches and manages MarkLogic resources across all namespaces in the cluster
- **Namespace-Scoped**: Watches and manages MarkLogic resources in selected namespaces

For detailed information on scope configuration, see [Operator Scope Configuration](./docs/operator-scope-configuration.md).

### Run MarkLogic Operator for Kubernetes using Helm Chart

1. Add MarkLogic Operator for Kubernetes Helm Repo:
```sh
helm repo add marklogic-operator https://marklogic.github.io/marklogic-operator-kubernetes/

helm repo update
```

2. For a new installation, choose one scope below. For an existing release, review [Upgrading from 1.3.x](#upgrading-from-13x) and follow the [CRD upgrade steps](#install-and-upgrade-the-crds).

**For cluster-scoped deployment (default - watches all namespaces):**
```sh
helm upgrade marklogic-operator marklogic-operator/marklogic-operator-kubernetes --version=1.4.0 --install --namespace marklogic-operator-system --create-namespace
```

**For namespace-scoped deployment, choose one example.**

Namespace scope requires `metrics.secure=false`. This exposes unauthenticated HTTP metrics on port 8080. Restrict access to trusted scrapers. Cluster scope defaults to authenticated HTTPS on port 8443. Create any additional watched namespaces first. Helm creates Roles and RoleBindings in those namespaces and the release namespace, which the manager always includes in its cache for leader election. Installation also requires cluster permissions for CRDs and storage read access.

```sh
# Watch the same namespace where operator is deployed
helm upgrade marklogic-operator marklogic-operator/marklogic-operator-kubernetes --version=1.4.0 --install --namespace marklogic-prod --create-namespace --set scope.type=namespace --set metrics.secure=false

# Or watch a different namespace
helm upgrade marklogic-operator marklogic-operator/marklogic-operator-kubernetes --version=1.4.0 --install --namespace marklogic-operator-system --create-namespace --set scope.type=namespace --set metrics.secure=false --set scope.watchNamespaces=marklogic-prod

# Or watch multiple namespaces
helm upgrade marklogic-operator marklogic-operator/marklogic-operator-kubernetes --version=1.4.0 --install --namespace marklogic-operator-system --create-namespace --set scope.type=namespace --set metrics.secure=false --set 'scope.watchNamespaces=prod\,staging\,dev'
```

See [Operator Scope Configuration](./docs/operator-scope-configuration.md) for more deployment options and examples.

3. Check the operator pod in the release namespace. Substitute `marklogic-prod` for the same-namespace example.
```sh
kubectl get pods -n marklogic-operator-system 
```

4. Use this command to verify CRDs are correctly installed:
```sh
kubectl get crd | grep 'marklogic'
```

### Operator memory settings

The operator's `manager` container requests `64Mi` of memory. In 1.4.0, its default
memory limit increases from `128Mi` to `512Mi`. These settings apply only to the
operator. MarkLogic Server and HAProxy have separate resource settings.

For larger deployments, monitor peak memory during operator startup and concurrent
cluster updates. To raise the limit to `1Gi`, include the following in the values
file you pass to Helm with `-f` on installation or upgrade.

```yaml
controllerManager:
  manager:
    resources:
      limits:
        memory: 1Gi
```

With Kustomize, use an overlay to patch `resources.limits.memory` on the `manager`
container of the base Deployment (`controller-manager` in namespace `system`).

### Upgrading from 1.3.x

Back up your databases, keep the MarkLogic Server image pinned and plan for pod restarts
during the operator upgrade.

* **Install the matching CRDs before starting the new controller.** Use the
  chart and controller from the same build, including when moving between
  release candidates. Dynamic EmptyDir groups record additional host IDs
  while replacing a Pod. An older Group CRD can discard this information.
  The controller requires a valid status checkpoint before sending init.
  See [dynamic host identity recovery](docs/dynamic-enode-hpa-technical.md#dynamic-host-identity-recovery).
* **Plan for lost PVC-backed dynamic host registrations.** During ordinary
  scale-down, a registered host can reattach its retained PVC without cleanup.
  When 1.4.0 detects a missing registration, it pauses automatic rejoin
  and leaves the data intact, even with additional Job permissions.
  Before upgrading, check for outstanding cleanup Jobs and Pods. Match each
  retained data PVC to its previous host and check current membership.
  If a previously used volume has no corresponding host history or the
  registration is missing, preserve the PVC and contact Progress Support
  before upgrading. See
  [PVC restart recovery limits](docs/spec/Dynamic%20Host.md#pvc-backed-restart-recovery-handling).
* **Verify management TLS before upgrading.** The bootstrap group and all dynamic groups
  must have the same effective `tls.enableOnDefaultAppServers` setting. When TLS uses
  `tls.caSecretName`, 1.4.0 verifies the server chain against the Secret's `cacert.pem`
  and the Pod DNS name against a DNS subject alternative name (SAN). A CN alone fails.
  Check the bootstrap Manage endpoint (8002) for dynamic groups and object storage,
  and each dynamic Admin endpoint (8001) before joining, including future HPA ordinals.
  The operator verifies the Pod FQDN even when connecting by Pod IP. A CA Secret alone
  works only if the endpoint already presents a trusted certificate for that name.
  For named certificates the Pod selects the file by exact CN. The `copy-certs`
  init container requires an RSA server certificate and matching private key.
  Put the root CA and any issuing intermediate CAs in `cacert.pem`. The init
  container reads only the first certificate from `tls.crt` for chain validation.
  Check the certificate chain, key pair and Pod FQDN for the target group,
  namespace and cluster domain. Verify what the live ports serve before
  upgrading. The existing self-signed mode without a configured CA still
  encrypts traffic without verifying the server identity. Keep the CA configured
  for authenticated TLS.
* **Check the saved operator scope.** Chart 1.4.0 rejects a nonempty
  `scope.watchNamespaces` with `scope.type=cluster`. Before reusing 1.3.x values,
  set `watchNamespaces: ""` under `scope` and review `metrics.secure` (default `true` for
  cluster scope). If only selected namespaces should be watched, use `scope.type=namespace` and
  `metrics.secure=false`. Restrict access to the HTTP metrics port.
* **Check [operator memory](#operator-memory-settings) and namespace policies.**
  The new `512Mi` limit must fit the namespace's LimitRange and ResourceQuota.
  During a single-replica rolling upgrade, the old and new manager containers
  can overlap, counting a combined `640Mi` against the `limits.memory` quota
  with the default settings. Helm's `--reuse-values` can retain the old `128Mi`
  limit. To adopt the new defaults, use `--reset-values -f reviewed-values.yaml`.
  Include every override you want to keep in that file, including scope,
  image settings and any custom memory limit.
* **Check both image tags.** Verify the manager image and `HAPROXY_RELOADER_IMAGE`
  in the rendered Deployment. Under `controllerManager.manager`, check `image.tag`,
  `haproxyReloaderTag` and any `haproxyReloaderImage` override for stale 1.3.x tags.
  Quote numeric-looking image tags in values files. On the command line, use
  `--set-string controllerManager.manager.image.tag=12345`. Helm can otherwise
  interpret the tag as a number and render a different or invalid image.
* **Check `spec.haproxy.image` on existing clusters.** The new default
  `haproxytech/haproxy:alpine-3.4.9` does not replace a stored image such as the 1.3.1
  default `haproxytech/haproxy-alpine:3.4.3`. Changing the image rolls the HAProxy pods.
* **Review the HAProxy Service ports.** The Service now publishes the configured TCP
  and group-specific listeners. If you changed the Service to NodePort or LoadBalancer,
  review external access rules before upgrading. A port-based app server with
  `port: 18000` and `targetPort: 8000` receives traffic on HAProxy port 18000.
  HAProxy then connects to MarkLogic on port 8000.
* **Plan the Fluent Bit rollout.** Each logging group now mounts its own
  `<group>-fluent-bit` ConfigMap. Existing pods keep the shared configuration until
  replaced. For `OnDelete`, schedule a controlled rotation before changing log destinations
  or removing the group that owns the old ConfigMap. See the [migration notes](docs/log-collection.md).
* **Check group names ending in `-cluster`.** The Service named exactly like the group
  must have `clusterIP: None` for Pod DNS. If an older operator assigned it an IP,
  schedule a controlled replacement of that Service. The operator reports the conflict
  and leaves the existing Service intact. Keep the separate `<group>-cluster` client Service.
  For example, for a group called `data-cluster`, the following command should return
  `None`. The client Service is `data-cluster-cluster`.

  ```sh
  kubectl -n prod get service data-cluster -o jsonpath='{.spec.clusterIP}{"\n"}'
  ```

* **Check existing PVC requests before resizing.** Expansion requires `OnDelete`.
  Dynamic groups managed by a `MarklogicCluster` always use `RollingUpdate` and cannot
  use this resize procedure. For each claim template,
  compare the desired size with the largest storage request among that template's
  PVCs, including expansions still in progress. If a single PVC was expanded
  outside the operator, a smaller group target is rejected as a shrink. Review
  quota, capacity and cost before increasing the target for the remaining claims.

  ```sh
  kubectl -n prod get pvc -o custom-columns='CLAIM:.metadata.name,REQUEST:.spec.resources.requests.storage,CAPACITY:.status.capacity.storage'
  ```

* **HAProxy pods roll once.** Every HAProxy Deployment gains the hot-reload init container and
  sidecar (see [HAProxy configuration hot reload](#haproxy-configuration-hot-reload)). Some
  connections on each replaced pod are cut, so plan for downtime as described there. With the
  Helm chart, the init container image uses a fixed reloader tag (`haproxyReloaderTag`), so later
  operator upgrades do not roll HAProxy unless a release changes the reloader; kustomize and OLM
  installs still roll HAProxy on every operator image change unless `HAPROXY_RELOADER_IMAGE` is
  set to a fixed image. HAProxy pods now need egress to the Kubernetes API server; allow it if a NetworkPolicy restricts their egress,
  otherwise HAProxy configuration, Service and Ingress changes stop being applied.
* **`spec.haproxy.resources` is now applied, and HAProxy pods need more quota.** Operator 1.3.x
  ignored `spec.haproxy.resources` and always requested `250m` CPU / `128Mi` memory with no
  limits. 1.4.0 applies the configured requests and limits to the HAProxy container, so a memory or
  CPU limit now takes effect. **Raise a `128Mi` memory limit before upgrading:** 1.4.0 reloads
  HAProxy in place, so old and new workers share the limit while client connections drain. In
  testing, a `128Mi` limit (the value earlier samples used) was OOMKilled on the first reload with
  open client connections, dropping every connection; the same load peaked at about `232Mi` on an
  8-core node, and HAProxy memory grows with the node's core count. The samples now use `512Mi`,
  which held for that test load; size the limit for your node size, connection count, and reload
  frequency, because active long-lived connections keep old workers (and their memory) alive.
  The reloader sidecar requests `10m` CPU and `32Mi` memory, so a default pod requests
  `260m`/`160Mi`. When limits are configured, the
  sidecar and the init container get the same CPU and memory limits, so the pod's limits double.
  If a namespace's ResourceQuota requires limits, configure `spec.haproxy.resources.limits` (or a
  LimitRange default); without either, HAProxy pods were already rejected in 1.3.x. Check each
  workload namespace's quota (including the rollout surge) before upgrading, and afterwards confirm
  that `kubectl rollout status deployment/marklogic-haproxy` completes in each namespace: the
  operator upgrade succeeding does not mean every HAProxy rollout did.
* **TLS-enabled groups get a pod-template change.** The `copy-certs` init container image moved
  from `redhat/ubi9:9.8` to `redhat/ubi9:9.9`. With `updateStrategy: RollingUpdate` the MarkLogic
  pods of every group with `tls.enableOnDefaultAppServers: true` are restarted; with `OnDelete` the
  change applies at each pod's next restart. Mirror the new image first in air-gapped registries.
* **`groupConfig.enableXdqpSsl: false` now takes effect.** Operator 1.3.x ignored `false` in a
  `MarklogicCluster` group (XDQP SSL stayed enabled). 1.4.0 honors it: the group's pods are updated
  and XDQP SSL is disabled for that MarkLogic group when its bootstrap pod restarts. To keep XDQP SSL
  enabled, set the field to `true` or remove it before upgrading.
* **Scale retained replicas back up before selecting a VolumeAttributesClass.** PVCs left behind by
  a 1.3.x scale-down carry no 1.4.0 ownership record. If a group selects a VolumeAttributesClass
  while such PVCs exist, a later scale-up that would reuse them is held, because the operator does
  not attach an unverified claim. Scale those groups back up (and verify the reused data) before
  selecting a class, or remove the selection, scale up, and select it again. See
  [VolumeAttributesClass](./docs/volume-attributes-class.md).

### Dynamic E-node autoscaling and teardown

Dynamic E-nodes require MarkLogic 12 or later. Opted-in HPAs target the
`MarklogicGroup` through its `/scale` endpoint; the operator safely realizes
the requested capacity.

For autoscaling configuration and an `autoscaling/v2` HPA example, see the
[administrator/engineering guide](./docs/dynamic-enode-hpa-technical.md) and
[application developer guide](./docs/dynamic-enode-hpa-guide.md). The consolidated
[teardown specification and operational reference](./docs/spec/dynamic-enode-teardown-functional-spec.md)
covers requirements, state transitions, checkpoints, recovery, diagnostics and
validation boundaries.

### HAProxy configuration hot reload

With HAProxy enabled, set `spec.haproxy.replicas` to at least one or omit it for the
default of one. A non-positive value reports a failed reload and leaves any existing
Deployment unchanged. Correct the replica count before retrying dynamic scale-in.

HAProxy uses a pod-local sidecar for validated master-worker reloads by default;
the operator does not require `pods/exec`, and no additional field is needed.
An init container copies the reloader from the operator image into a volume that
HAProxy and the sidecar mount read-only; the sidecar then runs it from the HAProxy
image, always as a non-root user, so candidates are validated with the same HAProxy
binary and libraries that serve traffic. The sidecar reads the candidate configuration
through the Kubernetes API (its ServiceAccount may `get` that one ConfigMap and `patch`
one status ConfigMap, nothing else), so a configuration change normally completes in a few
seconds; the ConfigMap mounted into the pod is used only as a fallback. If a replica never acknowledges a phase,
the operator abandons or rolls back the change after 10 minutes and reports the pods
involved in the `HAProxyReloadReady` condition and Events; a liveness probe restarts
a sidecar that stops making progress. An activation that passes validation but fails
when HAProxy starts (for example, a port that is already in use) is rolled back on every
replica and is not retried until the spec changes (see "Retrying a failed configuration"
below); HAProxy itself pauses the listeners of the affected pod for a couple of seconds
while it tries and restores the previous configuration.
Subsequent configuration-only changes preserve HAProxy pods, containers, and active connections.
Image, security context, certificate volume, and other pod-template changes still
require a rollout.

**Upgrading to 1.4.0 interrupts HAProxy connections (plan for downtime).** Existing HAProxy
Deployments change their pod template in 1.4.0 (reloader sidecar, init container, volumes), so
Kubernetes rolls every HAProxy pod once when the operator is upgraded. What to expect:

* **Timing.** The roll starts after the upgraded operator has restarted and reconciled the
  cluster, not at the moment you run the upgrade. How long it takes depends on your environment
  (the number of replicas, image pull times, and how quickly the pods become Ready).
* **Rolling update.** The Deployment uses the Kubernetes default rolling update: up to 25% of the
  replicas (rounded down) can be unavailable during the roll, and up to 25% (rounded up) extra pods
  are created. With up to three replicas, an old pod keeps accepting new connections until its
  replacement is Ready. With four or more replicas, an old pod can be removed while its
  replacement is still starting, so serving capacity can briefly drop.
* **Some existing connections are cut.** With the default HAProxy image, when Kubernetes stops an
  old pod, the pod stops receiving new connections once it is removed from the Service endpoints.
  Requests already in flight can finish, and HTTP keep-alive connections are closed after their
  current response. The grace period (30 seconds by default) starts when the pod begins
  terminating. Connections still open at the deadline, including TCP sessions, can be cut.
  MarkLogic may have processed a request even if the client received no response. Retry only
  if the operation is safe to repeat or you have confirmed that it was not applied.
* **A few new requests can fail.** While the new pods take over, a small number of new requests can
  fail with a connection error, usually only around the moment each pod is replaced. The number
  depends on your traffic and environment, so clients should retry idempotent requests.
* **Single replica.** With one HAProxy replica, Kubernetes by default starts the replacement pod
  first and stops the old pod only after the replacement is Ready. Clients connected to the
  old pod may still need to reconnect. Use at least
  two replicas (`spec.haproxy.replicas`) and run the upgrade in a maintenance window.
* **Pull failures stall, not break.** If the new pods cannot pull the reloader image, the rollout
  stalls and the pods that have not been replaced yet keep serving until you fix the image or the
  pull secret.
* **One time.** After the upgrade to 1.4.0, configuration changes are hot reloads. With the Helm
  chart's default reloader image, operator upgrades no longer roll HAProxy unless a release
  changes the reloader (see "Operator upgrades and the reloader image"). With kustomize or OLM,
  see "Using a different image" in that section.

**Operational requirements.**

* **HAProxy 2.7 or later is required.** Hot reload does not work with HAProxy 2.6 or earlier:
  every reload would be reported as failed and rolled back. The default HAProxy image meets this
  requirement. If you set `spec.haproxy.image`, use version 2.7 or later.
* **Retrying a failed configuration.** If a configuration passes validation but HAProxy cannot
  start it on a pod (for example, a port is in use), the operator restores the previous
  configuration and reports `Failed`. It does not apply the same configuration again until you
  change the spec, because every attempt briefly interrupts the affected pod. The same applies if
  a pod hit a temporary error. After you fix the cause, you can retry without editing the spec by
  deleting the `marklogic-haproxy-candidate` ConfigMap; the operator recreates it and applies the
  configuration again. A configuration that fails validation is never applied; correct the spec.
* **Image pull access.** The init container that installs the reloader pulls the reloader image,
  which is an operator image (see below). `spec.haproxy.imagePullSecrets` is applied to the HAProxy
  pods and is used for **all** their containers, including that init container, so if the image is
  in a private or air-gapped registry, its credentials must be in that one list (there is no
  separate secret for the reloader image). If the HAProxy image and the reloader image are in
  different private registries, the list must contain credentials for both. The chart's top-level
  `imagePullSecrets` applies only to the operator's own pod. Without access, new pods stay in
  `Init:ImagePullBackOff` and a rollout, including the 1.4.0 upgrade rollout, stalls while the old
  pods keep serving. A node that already holds the image can start pods without the secret, so
  verify the secret rather than relying on a node cache.
* **Operator upgrades and the reloader image.** Each HAProxy pod runs an init container that
  installs the reloader from the *reloader image*, which is an operator image. Because this image
  is part of the pod definition, changing it restarts the HAProxy pods. So that routine operator
  upgrades do not restart HAProxy, the Helm chart does not use the tag of the running operator.
  It uses `<image.repository>:<haproxyReloaderTag>`, where `haproxyReloaderTag` is a fixed tag set
  in the chart's `values.yaml`. The tag changes only in a release that changes the reloader, and
  the release notes of that release say so.
  * **Operator upgrade without a reloader change:** the HAProxy pods are not restarted.
  * **Operator upgrade with a reloader change:** the HAProxy pods are restarted once, with the same
    impact as the 1.4.0 upgrade described above.
  * **Keep the image available.** The reloader image must stay in your registry for as long as
    HAProxy pods use it. If it is deleted, new HAProxy pods (for example after scaling up or a
    node replacement) fail with `ImagePullBackOff`.
  * **Image scanners.** A scanner reports the age and dependencies of the reloader image until the
    tag moves forward.
  * **Using a different image.**
    * Helm, mirrored operator image: set `controllerManager.manager.image.repository`. The reloader
      image follows that repository with the fixed tag, so mirror that tag too.
    * Helm, any other image: set `controllerManager.manager.haproxyReloaderImage`, or
      `controllerManager.manager.haproxyReloaderTag` to use another tag. This is also how to
      install the chart from a branch before the release image exists: point it at an image you
      built.
    * kustomize, OLM and other manifests: set the `HAPROXY_RELOADER_IMAGE` environment variable of
      the operator. The kustomize manifests in `config/` leave it empty, and the operator then
      uses its own image, so every operator image change restarts the HAProxy pods. Set it to a
      fixed image to get the behavior of the Helm chart.
    * Changing the reloader image restarts the HAProxy pods once.

  Other changes to the pod definition (HAProxy image, security contexts, affinity, node selector,
  tolerations, TLS Secret) also restart the pods.

**Unreachable replicas.** Pods that are being deleted (for example on a node that became
unreachable) do not take part in a reload and never block it. If a replica stops acknowledging, a
rollback that does not complete within 10 minutes is closed and reported as `Failed`; a replica
that comes back converges to the committed configuration, and a corrected spec can then be applied.

**Testing.** The tests that drive a real HAProxy skip when no `haproxy` binary is on `PATH`. Run
them in the HAProxy image the operator deploys with `make test-haproxy-integration`; with
`HAPROXY_INTEGRATION=required` a missing binary fails the tests instead of skipping them.

**Stats page credentials.** When `haproxy.stats.auth.enabled` is true, the generated HAProxy
configuration contains only a salted SHA-512 hash of the password (a `userlist`), so the
ConfigMaps, the pods and the logs never contain it. The user name must be 1-64 characters from
`A-Z a-z 0-9 . _ @ -` and the password must not be empty; otherwise the HAProxy status is `Failed`
and names the field. The password itself is still part of the `MarklogicCluster` spec, so restrict
read access to that resource. The Prometheus `/metrics` endpoint on the stats port is not covered
by this authentication. Changing the password is applied as a normal hot reload; applying the
same password again changes nothing.

**Draining workers.** After a reload, a worker of the previous configuration keeps serving its open
connections until they finish naturally. Generated configuration deliberately has no
`hard-stop-after`: a long-running query or load must not be terminated merely because
a reload happened. Existing client/server idle timeouts still apply. Old workers can
therefore remain indefinitely and consume resources; monitor `oldWorkers` in each
pod's entry in the `marklogic-haproxy-reload-status` ConfigMap. Reports include pod
identity and fresh, verified process observations; a missing or stale report is not
proof that connections have finished.

**Path-based routing.** Use `/team` for a subtree. It matches `/team` and
`/team/child` and excludes `/teamx`. The root path `/` keeps the original
request path. More specific paths take precedence. TCP listeners that span
multiple groups resolve each Pod through its own group Service.

**Ingress and group overrides.** Each cluster-level app path must have a
matching HTTP listener after group overrides. A nonempty group `appServers`
list replaces the inherited list. A path listener must match the path and
target port. A direct listener must match the public port and target port.
If both match exactly, the cluster routing mode selects the listener.
A trailing slash alone cannot move a direct rule to the shared listener.

Ingress treats `/team` and `/team/` as the same Prefix. HAProxy keeps the
configured group paths and their backend pools separate. A listener for
`/team/` alone does not handle `/team` or `/team/child`. These requests
can reach a less specific route or return HTTP 503. Use the same spelling
without a trailing slash on both the cluster and the group for a subtree.

A group-only app does not automatically get an Ingress rule. On a shared
frontend, a public `/team` prefix can still reach a group route such as
`/team/b`. HAProxy selects a backend by path across that frontend. Adding
a host to Ingress does not isolate that host's group routes.
Disabling Ingress management can leave the previous rules in place. Verify
the live Ingress and Service before treating a path as withdrawn.
Keep internal routes outside public prefixes and check access controls
before enabling the Ingress.

Each path listener needs a nonempty path.
A generated prefix must resolve to one backend for its host. When no matching
listener exists, correct the group overrides or remove the stale public rule.
Enabling HAProxy with no active listeners also fails validation. The last
working configuration can still serve traffic after a rejected update.
Check the Service, Ingress and committed configuration before assuming a
route has been withdrawn.

**Dynamic scale-out.** HAProxy adds HTTP and TCP backends only for ready Pods
whose current UID matches the recorded MarkLogic membership. A replacement Pod
must establish membership before it can receive new traffic. Verify the group
host records and the committed HAProxy configuration after scaling.

**Dynamic scale-in.** A durable operation drains one highest-ordinal pod at a time,
independently of busy lower ordinals. It verifies HAProxy exclusion and natural
old-worker completion, then checks host-specific requests and queued/executing
Task Server work through the bootstrap Management API on port 8002.
The operator prefers Digest. It accepts a Basic challenge only for a bootstrap
server configured for path-based routing. Before upgrading a custom Basic-only
server, confirm that configuration or enable Digest. Use TLS with a trusted CA
to protect credentials. When TLS is enabled, the operator reads `cacert.pem`
from the configured `caSecretName` and verifies the Pod DNS name, including
when joining by Pod IP. An invalid or missing configured CA blocks the request.
The bootstrap and joining servers can use separate CA Secrets. Without a
configured CA, self-signed deployments still skip certificate verification.
Fresh identity, workload and routing checks precede irreversible actions; unavailable
evidence never means idle. EmptyDir membership is removed and absence confirmed;
PVC-backed membership and PVC contents are retained, with `Retain` policies and
safe owner references required. The StatefulSet is reduced by exactly one and only
the operator's matching cleanup finalizer is released.

The nine-phase `status.dynamic.drain` operation exposes group conditions
`DynamicDrainInProgress`, `DynamicDrainBlocked` and `DynamicDrainReady`, plus a parent
`DynamicScaleInBlocked` summary. The default 300-second timeout blocks rather than
forces deletion; polling defaults to five seconds. Explicit retries and verified
pre-commit cancellation are supported. Committed retirement finishes before normal
scale-up. Direct/other-proxy traffic remains outside routing control. Install updated CRDs
before the operator; legacy checkpoints migrate automatically. A live busy-query
scale-in/out test confirmed PVC reuse.

If the active target is externally deleted or evicted before the replica patch,
including after authorization or during timeout/cancellation, the operator
emits `DynamicDrainUnplannedTermination` and persists
`status.dynamic.drain.unplannedTermination: true`. It performs identity-bound,
storage-aware cleanup, completes the single recorded reduction and releases
only its own finalizer. Identity and PVC-retention protections still apply,
but the graceful deadline and HAProxy/work gates do not strand an already
terminating target. This is degraded cleanup, not a successful graceful drain;
raised desired capacity is restored through normal scaling afterward.
Focused envtest coverage verifies externally initiated deletion of a busy
target using a fake MarkLogic client; it is not a live eviction test.

Removing a previously generated `hard-stop-after` is itself a hot reload. Workers
already started with that directive retain their original policy; it cannot be
revoked retroactively by a new configuration. The one-time migration to sidecar-based
reloads and other pod-template changes still require a rollout. Neither an upgrade
nor infrastructure failure can be described as guaranteed connection-preserving.

### Install MarkLogic Cluster
Once MarkLogic Operator Pod is running, use your custom manifests or choose from sample manifests from this repository located in the `./config/samples` directory.
Replace `<namespace-name>` with a namespace watched by the operator. Create it if needed.
```sh
kubectl create namespace <namespace-name>
```

From the repository root, deploy the [quick-start sample](./config/samples/quick-start.yaml) (`single-node`, two replicas in the `node` group).
```sh
kubectl apply -f config/samples/quick-start.yaml --namespace=<namespace-name>
```

Once the installation is complete and the pod is in a running state, the MarkLogic Admin UI can be accessed using the port-forwarding command:
```sh
kubectl port-forward <pod-name> 8000:8000 8001:8001 --namespace=<namespace-name>
```

If you used the automatically generated admin credentials, use these steps to extract the admin username, password, and wallet-password from a secret:

1. Run this command to fetch all of the secret names:
```sh
kubectl get secrets --namespace=<namespace-name>
```
The MarkLogic admin secret name is in the format `<marklogicCluster-name>-admin`. For example, if the markLogicCluster name is `single-node`, the secret name is `single-node-admin`.

2. Using the secret name from step 1, retrieve the MarkLogic admin credentials using these commands:
```sh
kubectl get secret single-node-admin --namespace=<namespace-name> -o jsonpath='{.data.username}' | base64 --decode; echo

kubectl get secret single-node-admin --namespace=<namespace-name> -o jsonpath='{.data.password}' | base64 --decode; echo

kubectl get secret single-node-admin --namespace=<namespace-name> -o jsonpath='{.data.wallet-password}' | base64 --decode; echo
```

For additional manifests to deploy a MarkLogic cluster inside a Kubernetes cluster, see [Operator manifest](https://docs.progress.com/bundle/marklogic-server-on-kubernetes/operator/Operator-manifest.html) in the documentation.

For Fluent Bit log collection configuration, including secret-backed environment variables for authenticated OpenTelemetry exports, see [Fluent Bit Log Collection](./docs/log-collection.md).

### Change Disk Performance

**VAC requires Kubernetes 1.34 or later for GA support.** Kubernetes 1.34
introduced the GA `storage.k8s.io/v1` VAC API; see the
[official Kubernetes VolumeAttributesClass documentation](https://kubernetes.io/docs/concepts/storage/volume-attributes-classes/).

Operator 1.4 adds VolumeAttributesClass support for selecting and changing CSI
volume performance without a VAC-driven Pod restart or capacity change. See
[Change Disk Performance](./docs/volume-attributes-class.md) for Kubernetes/CSI
prerequisites, AWS EBS gp3 profiles, cluster/group examples, monitoring,
troubleshooting, and required RBAC. See
[RBAC and Upgrades](./docs/volume-attributes-class.md#rbac-and-upgrades) for the
feature and upgrade permissions, and
[Troubleshoot Safely](./docs/volume-attributes-class.md#troubleshoot-safely) for
unsupported, missing-class, and native modification failures.

### Configure Object Storage Credentials
`spec.objectStorage` on a `MarklogicCluster` applies AWS S3 and/or Azure Blob credentials as a cluster-wide MarkLogic setting through the bootstrap host's Management API. Credentials always come from Secrets in the cluster's namespace; see [object-storage.yaml](./config/samples/object-storage.yaml).

Before referencing real credentials, set `tls.enableOnDefaultAppServers: true` and configure `tls.caSecretName`. Verify HTTPS on the bootstrap Manage endpoint (8002) with a trusted CA and a certificate covering the pod DNS name. The sample uses the `default` namespace and omits TLS. Copy only the providers you need into your cluster manifest, preserving its TLS settings.

| Provider | Required Secret keys | Optional keys |
|---|---|---|
| `aws` | `accessKey`, `secretKey` | `sessionToken` |
| `azure` | `storageAccount`, `storageKey` | none |

* Leading and trailing whitespace is trimmed; extra keys are ignored. Removing or emptying `sessionToken` applies the credentials without a token. Refreshing temporary credentials before they expire is up to you.
* Only `authType: secret` is supported. `region` is informational.
* The bootstrap admin identity needs the `manage-admin` and `security` roles (or `manage`/`manage-admin` plus the `credentials-set-aws`/`credentials-set-azure` privileges).
* Updating a referenced Secret rotates the credentials; no change to the cluster spec is needed.

Each provider reports an independent result in `status.objectStorage.<provider>`:

| Phase | Meaning |
|---|---|
| `Pending` | A required application is waiting for the bootstrap host (`BootstrapNotReady`). |
| `Applied` | MarkLogic accepted the credentials. |
| `Detached` | The Secret was deleted after a recorded successful application. |
| `Failed` | The Secret or the application failed; see `reason` and `message`. |

`Applied` alone does not mean the current Secret was applied. Before relying on the credentials (or deleting the Secret), check that `observedGeneration` equals the cluster's `metadata.generation`, `observedSecret` equals the current Secret's name, UID and resourceVersion, and `detachEligible` is `true`. Cloud access is not verified by the operator.

You can delete a provider's Secret after a successful application; the provider becomes `Detached` and the credentials already stored in MarkLogic keep working (temporary credentials can still expire). Recreating the Secret re-applies the credentials. Removing a provider from the spec stops management but does not revoke credentials in MarkLogic.

After fixing an external problem, such as MarkLogic privileges, retry a failed provider by changing the value of the `marklogic.progress.com/reconcile-request` annotation on the `MarklogicCluster`. This annotation is not propagated to the MarkLogic pods, so it does not restart them. Do not put credentials in annotations or manifests.

### Install and upgrade the CRDs

Establish both 1.4.0 CRDs before starting the new controller. Older schemas can discard object storage status and dynamic host identity history. Stop on any error.

* **Fresh Helm install.** Let Helm create both CRDs with the correct release ownership. Do not pre-apply them with `kubectl`.
* **Helm upgrade.** Substitute your existing release name and namespace. Save all intended overrides in `reviewed-values.yaml`, including scope, watch list, metrics, images and manager replica count.
```sh
release=marklogic-operator
ns=marklogic-operator-system
chart=marklogic-operator/marklogic-operator-kubernetes
helm template "$release" "$chart" --version 1.4.0 -n "$ns" -f reviewed-values.yaml --show-only templates/marklogiccluster-crd.yaml --show-only templates/marklogicgroup-crd.yaml > operator-crds.yaml &&
kubectl get crd marklogicclusters.marklogic.progress.com marklogicgroups.marklogic.progress.com -o custom-columns='NAME:.metadata.name,RELEASE:.metadata.annotations.meta\.helm\.sh/release-name,NAMESPACE:.metadata.annotations.meta\.helm\.sh/release-namespace' &&
kubectl apply --server-side --dry-run=server -f operator-crds.yaml
```
Stop if either CRD's release name or namespace is missing or differs. Resolve conflicts with the field owner and repeat the dry run before stopping the manager. Add `--force-conflicts` to both the dry run and apply only if the owner approves transferring **all** conflicting fields.
```sh
kubectl -n "$ns" scale deployment/marklogic-operator-controller-manager --replicas=0 &&
kubectl -n "$ns" get pods -l control-plane=controller-manager
```
Wait for the old manager pods to terminate, then apply both CRDs and restore the manager.
```sh
kubectl apply --server-side -f operator-crds.yaml &&
kubectl wait --for=condition=Established crd/marklogicclusters.marklogic.progress.com crd/marklogicgroups.marklogic.progress.com --timeout=60s &&
helm upgrade "$release" "$chart" --version 1.4.0 -n "$ns" --reset-values -f reviewed-values.yaml --wait
```
* **Kustomize upgrade.** Resolve conflicts before stopping the manager. Adapt these repository defaults to your reviewed 1.4.0 overlays.
```sh
kustomize build config/default | kubectl apply --server-side --dry-run=server -f - &&
kubectl -n marklogic-operator-system scale deployment marklogic-operator-controller-manager --replicas=0 &&
kubectl -n marklogic-operator-system get pods -l control-plane=controller-manager
```
After the old manager pods terminate, apply the CRDs first.
```sh
kustomize build config/crd | kubectl apply --server-side -f - &&
kubectl wait --for=condition=Established crd/marklogicclusters.marklogic.progress.com crd/marklogicgroups.marklogic.progress.com --timeout=60s &&
kustomize build config/default | kubectl apply --server-side -f -
```

After upgrading, verify HTTPS and reapply any [object storage settings](#configure-object-storage-credentials) pruned by the old schema. Keep each provider Secret until its status checks pass.

## Clean Up

#### Cleaning up MarkLogic Cluster
To remove the [quick-start example](#install-marklogic-cluster), confirm the context, namespace and cluster name (`single-node`). Back up your data and keep the operator running until finalizers complete.
```sh
kubectl delete -f config/samples/quick-start.yaml --namespace=<namespace-name>
kubectl get pvc -n <namespace-name>
```

**Deleting a PVC can destroy its backing storage.** Check each claim's owner and the bound PV's reclaim policy before deleting a claim by name. The label `app.kubernetes.io/name=marklogic` can match other groups.

Removing a dynamic group from `spec.markLogicGroups` leaves its child group and host registrations in place. Coordinate permanent retirement with Progress Support while the operator and bootstrap host are available.

#### Deleting Helm chart
Finish pending operations first. Uninstalling stops reconciliation. Use your release name and namespace, and keep the namespace if it contains other resources.
```sh
helm uninstall marklogic-operator --namespace marklogic-operator-system
```

> **Note for version 1.2.0 and later:** The MarkLogic Operator includes the `helm.sh/resource-policy: keep` annotation. When you delete the operator using the Helm command above, the Custom Resource Definitions (CRDs) and your existing MarkLogic deployments are preserved and will **not** be deleted automatically. 

#### Deleting Custom Resource Definitions (CRDs)
**Warning:** Deleting a CRD deletes all resources of that type across the Kubernetes cluster. Keep both CRDs unless you confirm that no instances remain in any namespace and no other installation needs them.

```sh
kubectl get marklogicclusters,marklogicgroups --all-namespaces
```

## Pod Scheduling with Taints and Tolerations

The MarkLogic Operator supports Kubernetes taints and tolerations for advanced pod scheduling control. This feature enables:

- **Dedicated Node Pools**: Reserve nodes exclusively for MarkLogic workloads
- **Multi-Tenant Isolation**: Isolate different customer or department workloads
- **Cost Optimization**: Use spot instances or preemptible nodes with graceful handling
- **Performance Optimization**: Run on specialized hardware (high-memory, GPU nodes, etc.)
- **Compliance**: Enforce workload segregation and zone isolation

### Quick Start

1. Taint nodes for MarkLogic workloads:
```sh
kubectl taint nodes node-1 node-2 node-3 marklogic-pool=true:NoSchedule
kubectl label nodes node-1 node-2 node-3 marklogic-pool=true
```

2. Configure tolerations in your MarkLogic cluster:
```yaml
apiVersion: marklogic.progress.com/v1
kind: MarklogicCluster
metadata:
  name: my-ml-cluster
spec:
  image: progressofficial/marklogic-db:12.1.1-ubi9-rootless-2.4.0
  
  markLogicGroups:
  - name: dnode
    replicas: 3
    isBootstrap: true  # Must have at least one bootstrap group for cluster initialization
    
    nodeSelector:
      marklogic-pool: "true"
    
    tolerations:
    - key: marklogic-pool
      operator: Equal
      value: "true"
      effect: NoSchedule
```

**Important**: Use a `MarklogicCluster` (not standalone `MarklogicGroup`) with a bootstrap group. The cluster reconciler generates required admin Secrets (`<cluster-name>-admin`) that pods need for startup. Standalone groups without a cluster won't have these credentials and will fail to start.

### Configuration Reference

| Field | Description | Required |
|-------|-------------|----------|
| `key` | Taint key to match | Yes |
| `operator` | `Equal` or `Exists` | Yes |
| `value` | Taint value (required for `Equal`) | For `Equal` operator |
| `effect` | `NoSchedule`, `NoExecute`, or `PreferNoSchedule` | Yes |
| `tolerationSeconds` | Grace period before eviction (for `NoExecute` only) | Optional |

### Examples

**Multiple tolerations:**
```yaml
tolerations:
- key: performance-tier
  operator: Equal
  value: premium
  effect: NoSchedule
- key: workload-type
  operator: Equal
  value: database
  effect: NoExecute
  tolerationSeconds: 600
```

**Spot instances with graceful eviction:**
```yaml
tolerations:
- key: spot-instance
  operator: Equal
  value: "true"
  effect: NoExecute
  tolerationSeconds: 1800
```

**Flexible matching (any value):**
```yaml
tolerations:
- key: environment
  operator: Exists
  effect: NoSchedule
```

### Combining with Other Scheduling Features

Tolerations work with `nodeSelector`, `affinity`, and `topologySpreadConstraints`:

```yaml
spec:
  nodeSelector:
    workload: database
  
  tolerations:
  - key: database-pool
    operator: Equal
    value: "true"
    effect: NoSchedule
  
  affinity:
    podAntiAffinity:
      preferredDuringSchedulingIgnoredDuringExecution:
      - weight: 100
        podAffinityTerm:
          labelSelector:
            matchLabels:
              app.kubernetes.io/instance: dnode  # Must match group name
          topologyKey: kubernetes.io/hostname
  
  topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: topology.kubernetes.io/zone
    whenUnsatisfiable: DoNotSchedule
    labelSelector:
      matchLabels:
        app.kubernetes.io/instance: dnode  # Must match group name
```

For more information, see the [Kubernetes Taints and Tolerations documentation](https://kubernetes.io/docs/concepts/scheduling-eviction/taint-and-toleration/).

## Known Issues and Limitations

1. The `fluent/fluent-bit:5.1.0` image has high security vulnerabilities. The default image is `fluent/fluent-bit:5.2.1`; review its security status and select an approved Fluent Bit or alternate image that meets your requirements before enabling log collection.
2. Known Issues and Limitations for the MarkLogic Server Docker image can be viewed using the link: [https://github.com/marklogic/marklogic-docker?tab=readme-ov-file#Known-Issues-and-Limitations](https://github.com/marklogic/marklogic-docker?tab=readme-ov-file#Known-Issues-and-Limitations).
3. The cluster defaults to `OnDelete`, but pod template changes automatically roll its dynamic groups. Keep a dynamic group's `groupConfig.name` unchanged while its hosts are registered.
