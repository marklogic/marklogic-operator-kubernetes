# Dynamic E-node autoscaling and teardown: engineering and administrator guide

## Contract and scope

Dynamic E-node groups support user-managed Kubernetes `autoscaling/v2`
HorizontalPodAutoscalers (HPAs). The HPA chooses desired capacity; the operator
realizes it through joining and safe, sequential retirement. This applies to
cluster-owned and standalone dynamic groups, not bootstrap or static groups.
MarkLogic 12+ is required for dynamic hosts.

Read the [customer/developer guide](./dynamic-enode-hpa-guide.md) for deployable
configuration, the
[teardown functional specification](./spec/dynamic-enode-teardown-functional-spec.md)
for requirements, acceptance criteria, the state machine, checkpoint contract
and operational reference.

### Replica ownership

| Mode | Desired count | Parent reconciliation |
| --- | --- | --- |
| Cluster-owned, autoscaling omitted/false | Parent `spec.markLogicGroups[].replicas` | Reasserts the parent's count. |
| Cluster-owned, `dynamic.autoscaling.enabled: true` | Child `MarklogicGroup.spec.replicas` | Seeds new children from parent replicas; preserves existing child replicas, including when first enabling. |
| Standalone dynamic group | Its own `spec.replicas` | No parent; enable autoscaling on this group before attaching an HPA. |

For cluster-owned groups, the enable switch belongs on the **parent group
entry**. All other generated child settings remain parent-owned. The parent
replica value is an initialization seed and a future manual-mode count, not a
live mirror of HPA decisions. A recreated child uses the seed again.

Use only one replica writer: do not reconcile the child's replica field from
GitOps while an HPA owns it. Do not edit the StatefulSet, target the cluster
resource with HPA, or delete a pod to request planned scale-in.

### Scale API

The [group API](../api/v1/marklogicgroup_types.go) exposes:

| Scale field | Group field | Meaning |
| --- | --- | --- |
| `spec.replicas` | `.spec.replicas` | Requested count; nonnegative, default 1. |
| `status.replicas` | `.status.replicas` | Owned StatefulSet's observed pod count, not its desired or ready count. |
| `status.selector` | `.status.selector` | Serialized, group-specific StatefulSet pod selector used for metrics. |

`status.dynamic.desiredReplicas` and `status.dynamic.readyReplicas` describe
dynamic reconciliation and joined readiness separately. For example, during a
busy drain the scale interface may legitimately show desired 1 and actual 2.
Read errors or unverifiable ownership never become an observed zero count.
The selector/count are refreshed even when other initialization steps fail.

CRD subresources are kind-wide, so `/scale` is discoverable on all groups.
That is not a promise of supported HPA ownership for manual/static groups.
There is no admission webhook preventing an administrator from attaching a
misconfigured HPA. Opt-in controls replica authority; Kubernetes RBAC controls
who may update scale.

Verify installation and the runtime interface:

```sh
kubectl get crd marklogicgroups.marklogic.progress.com \
  -o jsonpath='{.spec.versions[0].subresources.scale}{"\n"}'
kubectl get --raw \
  /apis/marklogic.progress.com/v1/namespaces/ml/marklogicgroups/enode/scale
kubectl -n ml get marklogicgroup enode -o yaml
```

Install the matching operator and CRDs, whether using native manifests or Helm.
CRDs alone do not implement replica ownership or drain-safe routing.

`make helm` runs the Helmify post-processor, which synchronizes both chart CRD
specs from the generated native CRDs. This preserves the drain schema,
autoscaling configuration and group `/scale` subresource during regeneration.

The HPA controller identity needs `get` and `update` on
`marklogicgroups/scale`; check authorization using the identity appropriate to
your Kubernetes distribution. Built-in HPA controller roles normally include
generic scale permissions. Custom restricted roles may need adjustment.
The supplied group editor/viewer roles include corresponding scale access;
the operator does not require permission to create or delete HPAs.

### HPA example

After enabling the parent entry (or standalone group), use this user-managed
HPA with the CPU requests and cluster prerequisites in the
[complete configuration example](./dynamic-enode-hpa-guide.md):

```yaml
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: enode
  namespace: ml
spec:
  scaleTargetRef:
    apiVersion: marklogic.progress.com/v1
    kind: MarklogicGroup
    name: enode
  minReplicas: 2
  maxReplicas: 6
  metrics:
    - type: ContainerResource
      containerResource:
        name: cpu
        container: marklogic-server
        target:
          type: Utilization
          averageUtilization: 70
  behavior:
    scaleDown:
      stabilizationWindowSeconds: 300
      policies:
        - type: Pods
          value: 1
          periodSeconds: 60
```

Container-resource utilization avoids optional sidecars changing the
denominator. Metrics Server and a CPU request on `marklogic-server` are required.
Bounds, thresholds and behavior are workload-specific policy, not an operator
performance guarantee. Adapter-backed queue/latency metrics need separate setup.

## Reconciliation architecture

The [parent reconciler](../pkg/k8sutil/marklogicServer.go) preserves an owned
autoscaled child's current count when applying other configuration. A
resourceVersion conflict cannot overwrite a concurrent HPA update; reconciliation
retries using current state.

[Replica authority](../pkg/k8sutil/group_scale.go) is also checked by:

- [HAProxy generation](../pkg/k8sutil/dynamic_retirement.go): uncached reads
  resolve opted-in child counts for HTTP and TCP backends.
- [Destructive-action validation](../pkg/k8sutil/dynamic_drain_safety.go):
  parent/child enablement, identity and ownership must agree. Manual groups
  retain the parent/child count-equality requirement.
- [Cluster drain summaries](../pkg/k8sutil/dynamic_drain_cluster.go):
  observation freshness follows the authoritative count, not an old seed.

Child spec changes already trigger parent reconciliation. Desired-count
changes do not require changing the parent's generation to regenerate routing.
Missing or inconsistent autoscaled children fail routing reconciliation closed,
rather than rendering the parent's potentially stale seed as current capacity.

## Teardown sequence

```mermaid
flowchart TD
    H[HPA updates MarklogicGroup scale] --> P[Pending: bind highest ordinal and identities]
    P --> D[DrainingHAProxy: exclude target, activate reload]
    D --> W[Wait for natural old-worker completion]
    W --> Q[WaitingForWork: requests and queued/executing tasks are zero]
    Q --> R[RetiringHost: reverify identity, routing, workload and deadline]
    R --> S{Storage}
    S -->|EmptyDir| M[Remove membership and confirm absence]
    S -->|PVC| K[Retain membership and claims]
    M --> A[DeletingPod: authorize exact one-replica reduction]
    K --> A
    A --> C[Confirm exact pod disappearance and routing cleanup]
    C --> F[Completed; repeat if more scale-in is requested]
    D --> B[Blocked if evidence fails or deadline expires]
    Q --> B
```

This is configuration exclusion with natural worker draining, **not** an
HAProxy Runtime API DRAIN/MAINT workflow. Fresh configuration, transaction,
proxy UID/process and worker evidence are required before destructive actions.
A spec switch disabling HAProxy is not proof that existing proxies stopped.

The operator verifies the MarkLogic host ID/FQDN and requires zero active
requests, queued tasks and executing tasks. It rechecks the live deadline after
network observation before permitting membership removal or replica reduction.
Unknown observations never mean idle.

One operation retires one highest ordinal. Even if HPA requests several fewer
replicas at once, the operator does not bypass intermediate retirements.
Pre-commit scale-up cancels retirement only after verifying the same healthy
host and restored routes. After commitment, the bound retirement finishes
before recovery scale-up. PVC-backed ordinary scale-in retains membership,
claims and data; EmptyDir removes host membership before deletion.

The workflow controls operator-managed routes, not admission from direct
clients, other proxies or internal task producers. It cannot guarantee zero
disruption under every source of work. It does not kill queries/tasks or impose
an HAProxy old-worker lifetime.

### Timeout and termination settings

`dynamic.drainTimeoutSeconds` defaults to 300 (valid 10-86400), and
`dynamic.drainPollIntervalSeconds` defaults to 5 (valid 1-60). Each attempt
captures its timeout. Expiry latches `Blocked`; it never authorizes force.

Kubernetes `terminationGracePeriodSeconds` starts when a pod is actually
terminating; it does not bound the operator's earlier drain. Set it for the
application shutdown budget and consider a value at least as large as the
configured drain timeout, without treating that as a substitute for the
pre-deletion gates. Long-lived connections can prevent natural draining until
the operation times out.

### External deletion or eviction during a drain

An already terminating target cannot be made gracefully drained by holding a
finalizer. The operator emits `DynamicDrainUnplannedTermination` and persists
`status.dynamic.drain.unplannedTermination: true` before degraded cleanup.
It freshly verifies the original pod, StatefulSet, group/parent and host
identities, highest ordinal, replica count and PVC-retention safety. EmptyDir
membership is removed (or exact absence confirmed); PVC-backed ordinary
scale-in retains membership and claims. It finishes only the bound single
replica reduction, releases only its own finalizer and waits for disappearance.

This works during `Blocked`/timeout/cancellation and between authorization and
the replica patch, without a retry token. Raised desired replicas do not
restore routes to a terminating pod; ordinary scale-up follows cleanup.
HAProxy/work observations remain unknown, `DynamicDrainReady` remains false
and no graceful-drain guarantee is claimed. The graceful deadline and proxy/work
gates do not strand this cleanup, but identity and storage failures still block.
Other controllers' finalizers remain their responsibility.

## Operational verification and diagnosis

```sh
kubectl -n ml describe hpa enode
kubectl -n ml get marklogicgroup enode -o yaml
kubectl -n ml get marklogiccluster my-cluster -o yaml
kubectl -n ml get statefulset enode -o yaml
kubectl -n ml get events --field-selector involvedObject.name=enode \
  --sort-by=.metadata.creationTimestamp
```

Inspect the operation ID, target pod/host/StatefulSet UIDs, phase, attempt,
deadline, fresh HAProxy/MarkLogic observations and retirement checkpoint.
Authoritative group conditions include `DynamicDrainInProgress`,
`DynamicDrainBlocked` and `DynamicDrainReady`; the parent summarizes
`DynamicScaleInBlocked`. Expiring Events supplement, not replace, durable status.

Real transition reasons include `DynamicDrainStarted`,
`DynamicHAProxyDrained`, `DynamicDrainWaitingForWork`,
`DynamicPodDeletionAuthorized` and `DynamicDrainCompleted`.
There are no guaranteed `draining_traffic_started`-style log markers.

| Symptom | Action |
| --- | --- |
| HPA `FailedGetScale` / `FailedUpdateScale` | Check installed CRD, group resource name, target namespace and HPA-controller RBAC. |
| CPU metrics unknown | Check Metrics Server, CPU requests, target container name and pod readiness; HPA missing metrics do not mean zero load. |
| Child replicas revert | Confirm parent opt-in reached the child and no GitOps/second HPA writes replicas. |
| Actual count exceeds desired | Inspect active drain, old workers and work counters before assuming failure. |
| `DynamicHAProxyVerificationFailed` | Inspect reload status, configuration hashes, pod coverage and old workers; do not strip finalizers. |
| `DynamicMarkLogicStatusUnavailable` / authentication failure | Check bootstrap Management API port 8002, credentials and privileges. Offline does not mean empty. |
| `DynamicDrainTimedOut` | Resolve long-running work/proxy connections; explicitly retry or safely cancel. |
| `DynamicDrainIdentityChanged` | Investigate replacement/ownership/configuration changes before retrying. |
| `DynamicDrainUnplannedTermination` | Inspect the durable degraded-cleanup marker and membership/reduction checkpoint. Graceful draining is not guaranteed; do not manually remove finalizers. Identity/storage failures still require correction. |

For independent MarkLogic verification, use authenticated, authorized access to
the bootstrap Management API:

```text
GET /manage/v2/hosts?group-id=dynamic&view=status&format=json
GET /manage/v2/hosts/HOST_ID?view=status&format=json
GET /manage/v2/requests?group-id=dynamic&host-id=HOST_ID&format=json
GET /manage/v2/servers/TaskServer?group-id=dynamic&host-id=HOST_ID&view=status&format=json
```

Inspect request IDs/states and the same host's Task Server runtime status.
Under `server-status.status-properties`, `queue-size.value` is queue depth;
`threads.value` and the single matching `host-detail[].requests-count.value`
provide execution counts. The operator uses the greater execution count.
`queue-limit` and `max-threads` are configured capacities, not work counters.
Numeric and string counters are accepted; missing, malformed, errored or
aggregate/unbound responses block retirement.

All teardown observations use the bootstrap Management API on port 8002,
preserving host IDs as strings and verifying dynamic host/group identity.
Membership absence requires explicit `XDMP-NOSUCHHOST` responses; a hostname
rejoined with another ID blocks the operation. No App Services listener or
arbitrary evaluation privilege is required for teardown. Application listeners
are independent of monitoring. See the
[workload client](../pkg/mlmanage/workload.go) and
[read-only diagnostics](./spec/dynamic-enode-teardown-functional-spec.md#10-read-only-diagnostics).

For a blocked attempt, after addressing its cause:

```sh
OPERATION_ID=$(kubectl -n ml get marklogicgroup enode \
  -o jsonpath='{.status.dynamic.drain.operationId}')
: "${OPERATION_ID:?No recorded drain operation}"
kubectl -n ml annotate marklogicgroup enode \
  "marklogic.progress.com/drain-retry=$OPERATION_ID/$(date +%s)" --overwrite
```

Use a unique token. It refreshes the matching attempt once, not the safety
requirements. Adjusting timeout alone does not reset a latched attempt.
Remove/suspend the HPA before intentionally changing desired capacity to cancel
an operation; otherwise its next reconciliation can undo the manual change.

### Dynamic host identity recovery

An EmptyDir Pod can be replaced more than once while MarkLogic still lists
earlier members under the same hostname. Check the Pod UID together with
`status.dynamic.hosts[].podUID`, `memberPodUID`, `hostId` and `pendingInit`.
During recovery, `identityHistory.observed` records additional host IDs and
the Pod UID that could have joined with each ID. An empty value means the ID
predates a possible join. The history can exclude a stale member. It cannot
establish membership on its own. The controller clears it once a ready Pod
has confirmed membership with a nonempty ID.

The controller validates the status write before sending init. If the API
rejects the identity checkpoint, verify that the installed Group CRD matches
the running operator, including the `identityHistory` schema. Upgrading the
image alone can leave an incompatible schema.

Each unresolved ordinal can retain up to 16 additional IDs. Repeated reads
of one ID use one slot. If the controller cannot safely record another ID,
it sets `identityHistory.exhausted` and reports `HostIdentityHistoryFull`.
Automatic recovery and routing stop for that ordinal. Other ordinals can
still join. Preserve the status and compare Pod UIDs, creation times and
the live MarkLogic host list with the administrator before intervening.
Do not clear status or delete the Pod to bypass the check.

## Enable, disable and rollback

Enable on an existing stable, nonzero dynamic group; wait for the child's enable
flag and selector to be observed, then create its HPA. Enabling does not reset
existing capacity. Preserve the intended parent seed for child recreation.

To disable: remove or externally suspend the HPA, finish/cancel outstanding
retirement safely, then set the parent seed to the desired manual capacity and
disable autoscaling in the same parent update. Any decrease still drains.
For standalone groups, disabling does not reset the current desired count.
Kubernetes HPA has no generic `spec.suspend` switch.

Do not roll back to an older operator while leaving HPAs writing child scale.
Remove HPAs, return to a stable manual configuration and verify compatibility
of stored CRD/status fields before downgrading. Never use finalizer removal as
a normal rollback or drain-recovery mechanism.

## Validation boundaries

Local unit/envtest coverage checks scale API discovery, validation, status,
ownership conflicts, routing and busy retirement. Envtest has no HPA or
StatefulSet controller. The separate [real-HPA E2E](../test/e2e/14_dynamic_hpa_test.go)
uses fixed min/max bounds and existing workload helpers for PVC/EmptyDir;
it does not test CPU metric thresholds or require Metrics Server.
See [test instructions](../test/README.md) for running it on a disposable cluster.
Compilation alone must not be reported as a successful live HPA run.
