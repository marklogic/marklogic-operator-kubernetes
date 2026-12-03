# Dynamic E-node graceful drain and scale-in

## Scope and guarantees

Planned scale-in uses one durable operation per highest-ordinal target:
exclude HAProxy traffic, wait for existing connections and MarkLogic work,
apply the storage-specific membership policy, then reduce the StatefulSet by
exactly one replica. A busy lower ordinal does not prevent an idle higher
ordinal from retiring. Every subsequent target requires fresh checks.

This applies to dynamic groups owned by a cluster and standalone groups,
including HAProxy-disabled groups. `NotApplicable` HAProxy status means there
is genuinely no operator-managed route to check; missing reports or
configuration never mean success. Nonzero StatefulSet start ordinals block
HAProxy verification because backend generation does not support them.

Disabling HAProxy or a group's routing in the spec is not live proof of
exclusion. For cluster-owned groups, `NotApplicable` requires observing no
HAProxy pods (including terminating pods) and no Deployment or ReplicaSet
with nonzero or unspecified replicas that can recreate them. Otherwise the
normal current-configuration, reload and worker checks still apply; retirement
requires verified exclusion and natural completion of old workers. Disabling
cluster-wide HAProxy currently skips proxy reconciliation rather than deleting
existing proxies, so drain can remain blocked until live absence is verified
or the exclusion is activated and verified. Removing the HAProxy configuration
while proxies remain also blocks verification.

The operator does not kill queries, cancel tasks, shut down sessions, force
delete pods or impose a worker lifetime. A timeout blocks progress; it never
authorizes forced retirement. Action-boundary verification rechecks the live
clock after network observations; expiry during verification blocks membership
removal or replica reduction, even if the reconcile pass began before the
deadline. This controls operator-managed HAProxy traffic
only. Direct clients, other proxies and new internal tasks can submit work
after a zero observation. Absolute zero disruption requires additional
admission controls and is not guaranteed by this workflow.

For manually managed cluster-owned groups, change replicas through the parent's
`spec.markLogicGroups[]`. With `dynamic.autoscaling.enabled: true` on the parent
entry, HPA instead owns the child's `spec.replicas`; the parent count only seeds
new children. Standalone groups use their own `spec.replicas`. See the
[HPA technical guide](../dynamic-enode-hpa-technical.md) and
[application guide](../dynamic-enode-hpa-guide.md). Do not directly reduce
StatefulSet replicas or delete pods to request a planned drain.

## Implemented sequence

The [drain reconciler](../../pkg/k8sutil/dynamic_drain.go) runs before ordinary
scale-down can change replicas. It persists identity-bound status under
`MarklogicGroup.status.dynamic.drain` and uses uncached Kubernetes reads for
safety-critical decisions.

| Phase | Behavior |
| --- | --- |
| `Pending` | Persist operation ID, attempt, deadline and target identity; hold StatefulSet replicas. |
| `DrainingHAProxy` | Confirm current intended configuration on every serving proxy and wait for every old worker to exit naturally. |
| `WaitingForWork` | Poll the selected host's active requests and queued/executing tasks. Nonzero work is normal waiting. |
| `RetiringHost` | Recheck prerequisites and persist membership intent. Remove emptyDir membership and confirm absence, or retain PVC-backed membership. |
| `DeletingPod` | Persist an exact from/to reduction; revalidate before patching replicas. Release only this operator's finalizer on the matching pod UID, then wait for disappearance and route cleanup. |
| `Completed` | Retain the terminal record; start a new operation if further scale-in is requested. |
| `Blocked` | Preserve target, intent, error and `resumePhase`; take no new destructive action until safe recovery. |
| `Cancelling` | Before commitment, verify the original joined, healthy pod and compensate by restoring routing. |
| `Cancelled` | Compensation is confirmed and no deletion remains outstanding. |

### HAProxy exclusion and natural connection draining

HTTP and TCP generation omit ordinals above the authoritative requested replica
count (the child count for opted-in autoscaling). Explicit operation exclusions
additionally keep a committed target out
of routing if desired replicas later increase. Generation reads child status
uncached and continues reconciling while exclusions exist.

The existing candidate/prepare/commit hot-reload protocol activates the
configuration through private Unix sockets. Verification requires:

- The exact current intended and committed configuration hash and parent
  generation, with the current reload transaction idle.
- Reports bound to the current proxy pod UID and current transaction.
- A valid current worker PID and verified process observation.
- Observations no older than 15 seconds, with at most five seconds of future
  clock skew. Reports refresh every five seconds and on state changes.
- Full desired proxy coverage, no rollout overlap or terminating proxies, and
  zero old workers before retirement or pod deletion. At these action boundaries,
  any old worker blocks, even if its connections are unrelated to the retiring
  host. Cancellation route restoration and post-deletion route cleanup still
  require all fresh configuration, identity and process evidence above, but do
  not wait for old workers to finish unrelated connections.

Configuration activation alone is not connection completion. Old workers can
still serve established sessions after their backend disappears from the new
configuration. Generated configuration has no `hard-stop-after`; existing
client/server idle timeouts and external failures still apply. Long-lived
workers may retain resources indefinitely and need monitoring.

Workers started with an older hard-stop policy retain that policy. A new
configuration cannot revoke it. Installing the reloader sidecar or changing a
pod template requires a rollout, separate from configuration-only draining.

### MarkLogic workload and identity

The [workload client](../../pkg/mlmanage/workload.go) queries the configured
bootstrap Management API on port 8002, not App Services:

1. Resolve the exact pod FQDN through the actual MarkLogic group's host listing.
   Preserve unsigned 64-bit IDs as strings; reject ambiguous mappings.
2. Read the host's status, verify its exact ID/FQDN, group relation and
   `status-properties.status-detail.is-dynamic.value`, and require it online.
   Read host-filtered requests. Require the
   total, listed count and returned entries to be structurally consistent.
   A valid page is accepted, but its total remains authoritative. Partial
   request-state breakdowns are not reported as complete.
3. GET `/manage/v2/servers/TaskServer` with `group-id`, `host-id`, `view=status`
   and `format=json`. Verify Task Server identity, exactly one matching host
   relation/detail, and the same group ID/name as the host status. Require
   runtime `queue-size.value`, `threads.value` and the matching
   `host-detail[].requests-count.value`; execution count is the greater of the
   latter two. Counters may be JSON numbers or numeric strings, but must be
   unsigned integers. `queue-limit` and `max-threads` are capacities, not work.
4. Require active requests, queued tasks and executing tasks all to be zero.
   An unavailable/offline host, missing field or failed API is unknown, not idle.

A target that never joined may proceed only after a fresh name-bound membership
GET returns HTTP 404 with `XDMP-NOSUCHHOST`; a generic 404 does not prove absence.
For a bound target, both ID and hostname must be absent; a rejoined hostname
with another ID blocks. The operator does not invent an ID or issue a DELETE
for an unjoined host. A known host disappearing without recorded removal intent
still blocks.

GET monitoring supports Basic and Digest challenges, including multiple
challenges in one header. A supported Digest challenge is preferred; Basic is
used if offered when no usable Digest challenge is available.
Use the configured credential Secret and existing TLS policy. Basic over HTTP
remains compatible, although TLS is recommended to protect credentials.
Default-App-Server TLS retains existing self-signed-certificate compatibility;
this feature does not introduce CA configuration. Unavailable Management API
status or insufficient privileges block draining. Teardown does not require
port 8000, App Services or arbitrary evaluation privileges; the operator does
not create application servers. Responses/errors are bounded and sanitized;
duplicate fields, trailing data and embedded errors are rejected, and query
text and credentials are not persisted.

### Action-boundary checks and recovery

[Fresh action checks](../../pkg/k8sutil/dynamic_drain_safety.go) reobserve workload,
membership, HAProxy coverage and Kubernetes identities before membership removal
and before replica reduction. Persisted counters and timestamps are diagnostic
evidence, never reusable deletion permission.

The checkpoint binds group/parent identity, storage mode, StatefulSet UID,
pod UID, hostname and host ID. A changed identity, ownership, replica count
or intent blocks continuation. The target must still be the highest live
ordinal. Optimistic-lock writes protect status and replicas.

For emptyDir, persist `retirementCheckpoint.removalRequested` before DELETE.
After a failed or uncertain response, verify exact membership before retrying.
Confirmed absence can recover an applied DELETE; an error alone cannot.
After membership is removed, fresh absence replaces workload monitoring of
that now-unavailable host.

For replica updates, persist `replicasFrom`, `replicasTo` and `authorizedAt`.
Accept only the recorded StatefulSet UID and exact from/to counts. An
applied-but-failed response is recovered without another decrement. Recheck
identities before releasing the operator's finalizer, preserve other
finalizers, and wait for actual pod disappearance before another operation.

### PVC retention and reuse

PVC-backed retirement keeps MarkLogic host registration and does not delete
or reset the PVC or its MarkLogic configuration. Both StatefulSet PVC
retention policies are enforced as `Retain`. Referenced PVCs must exist and
not be terminating. Pod/StatefulSet garbage-collection owner references must
disappear before reduction; policy values alone are insufficient. The
operator waits for the StatefulSet controller and does not manually strip
those references.

Ordinary scale-up can reuse retained membership and the original PVC-backed
state. Whole-cluster restart and lost dynamic membership have a separate
restart/rejoin policy described in the [dynamic-host specification](./Dynamic%20Host.md).
A live PVC-backed 2 -> 1 -> 2 test confirmed reuse of the same PVC, volume
and MarkLogic host ID. Broader restart and failure-path validation remains deferred.

## Configuration and status

Configure these values in a parent's group entry under `dynamic`, or in a
standalone group's `spec.dynamic`:

```yaml
dynamic:
  drainTimeoutSeconds: 300
  drainPollIntervalSeconds: 5
```

Timeout range is 10-86400 seconds; polling range is 1-60 seconds. Deadlines
persist across reconciliation and restart. An explicit new attempt resets the
deadline; ordinary retries do not.

| Status field | Meaning |
| --- | --- |
| `operationId`, `attempt` | Stable target-operation ID; attempt starts at one. |
| `observedGeneration`, `requestedReplicas`, `heldReplicas` | Evaluated group generation, desired count and pre-reduction live count. |
| `target` | Pod name/UID/ordinal/FQDN/host ID, group and parent identity, StatefulSet UID and storage mode. |
| `phase`, `resumePhase`, `reason`, `message` | Current phase, safe recovery phase and actionable explanation. |
| `timeoutSeconds`, `startedAt`, `deadline`, `lastTransitionTime` | Attempt timing and last phase change. |
| `lastObservationTime`, `nextRetryAt`, `retryCount` | Latest monitoring attempt and transient backoff. |
| `haproxy` | Observation state, configuration hash, serving/confirmed proxy counts, optional old-worker count and successful-check time. Detailed UID/process proof stays in reload reports. |
| `marklogic` | Observation state, host ID, optional request/task counters and successful-check time. |
| `lastError` | Sanitized component, reason, message and occurrence time. |
| `retirementCheckpoint` | Drain observation time, membership policy/intent/outcome and exact authorized replica reduction. |
| `trafficRestoreAuthorized` | Verified cancellation may restore routing; revoked if target health/identity subsequently fails verification. |
| `unplannedTermination` | Durable degraded-cleanup marker for an externally terminating bound target; never proves traffic or work drained. |
| `lastHandledRetryToken`, `completedAt` | Deduplicated explicit retry and terminal time. Only the active or most recent operation is retained. |

Observation states are `Unknown`, `Verified` and `NotApplicable`. Unknown
counters are absent, never silently zero. HAProxy can be not applicable as
described above; MarkLogic can be not applicable only for verified never-joined
absence. Last successful timestamps do not authorize actions.

Authoritative group conditions are:

- `DynamicDrainInProgress`: a nonterminal operation exists, including blocked
  or cancelling.
- `DynamicDrainBlocked`: a required gate failed or the deadline expired.
  Busy work alone is not a blocker.
- `DynamicDrainReady`: fresh gates permit entering retirement for this target.
  It becomes false with `RetirementCommitted` after the checkpoint is consumed;
  it is not a deletion token. Missing evidence is reported as unknown.

The unified workflow removes legacy `DynamicHAProxyDrained` and
`DynamicMarkLogicDrained` conditions so stale success cannot contradict these
conditions. Existing unrelated conditions and `DynamicHostsReady` remain.
The parent publishes `DynamicScaleInBlocked`, naming blocked groups; unknown
child coverage is not reported as unblocked. Child watch predicates admit
routing/blocker transitions without reconciling on every counter update.

### Events

Transitions are persisted before events. Events include operation, attempt
and target identity, and are deduplicated by meaningful phase/reason change.
Counter-only polls do not generate events. Events are best-effort and
expiring; durable status remains authoritative.

Normal reasons: `DynamicDrainStarted`, `DynamicHAProxyDrained`,
`DynamicDrainWaitingForWork`, `DynamicDrainReady`, `DynamicHostRetired`,
`DynamicPodDeletionAuthorized`, `DynamicDrainCompleted`,
`DynamicDrainRecovered`, `DynamicDrainRetryRequested`,
`DynamicDrainCancelling` and `DynamicDrainCancelled`.

Warning reasons and recovery:

| Reason | Handling |
| --- | --- |
| `DynamicHAProxyVerificationFailed` | Keep exclusion; repair reload/report/coverage and reverify. |
| `DynamicMarkLogicStatusUnavailable` | Retry monitoring; an unavailable host is not empty. |
| `DynamicDrainStatusIncomplete` | Fix missing/malformed observations; require complete fresh evidence. |
| `DynamicDrainAuthenticationFailed` | Repair credentials/privileges; no automatic server-authentication changes. |
| `DynamicDrainIdentityChanged` | Latch blocked; require explicit retry or cancellation, without abandoning committed identity. |
| `DynamicHostRetirementFailed` | Reobserve membership before retrying uncertain removal. |
| `DynamicPodDeletionFailed` | Read exact StatefulSet/pod outcome; never decrement twice. |
| `DynamicDrainPVCNotRetained` | Wait for Retain policies and safe PVC ownership. |
| `DynamicDrainTimedOut` | Latch blocked; require explicit retry or cancellation. Never force deletion. |
| `DynamicDrainCancellationFailed` | Keep/reinstate exclusion until original membership, health and routing are verified. |
| `DynamicDrainUnplannedTermination` | Warn that graceful draining is not guaranteed. For the exact already terminating target, perform storage-specific membership cleanup, one replica reduction and release only the operator's finalizer. |

Status-write/read-back failures return an error before further side effects.
An event cannot substitute for a durable checkpoint.

### Retries and cancellation

Transient failures use jittered exponential backoff, capped at 30 seconds and
the remaining deadline. Healthy busy work uses the configured poll interval.
Timeout and identity changes latch `Blocked`; other recoverable failures can
resume within the attempt deadline.

Request a fresh attempt on the affected child or standalone group:

```sh
OPERATION_ID=$(kubectl -n ml get marklogicgroup "$GROUP_RESOURCE" \
  -o jsonpath='{.status.dynamic.drain.operationId}')
kubectl -n ml annotate marklogicgroup "$GROUP_RESOURCE" \
  "marklogic.progress.com/drain-retry=$OPERATION_ID/$(date +%s)" --overwrite
```

Use a distinct token for each request. Only a token matching the current
blocked operation is consumed, once, before use. It increments `attempt`
and refreshes the deadline, not permission to bypass checks. Pre-commit retry
can rediscover identity; committed retry keeps the original target and
uncertain removal/reduction intent. Parent reconciliation preserves the
child's annotation and finalizers.

Cancel by increasing replicas through the authoritative configuration so the
target is required again. Before retirement commits, verify the same ready,
joined, online host, authorize route restoration, confirm all proxy reports
and finish `Cancelled`. Identity/health are checked again while restoration
is pending; failure revokes authorization. A never-joined host cannot be
restored to routing as though it were joined. Once fresh reports confirm the
restored routes, old workers do not prevent cancellation from completing.

After removal intent or deletion commitment, preserve exclusion and finish
the recorded retirement first. Ordinary scale-up then recovers capacity;
never restore a removed host merely because desired replicas increased.
A timeout cannot undo an already accepted DELETE or replica patch. Inspect
the checkpoint and live outcome; never erase active status or remove
finalizers to bypass recovery.

## Upgrade and legacy checkpoint migration

1. Install updated native **or** Helm group and cluster CRDs first. Helm does
   not necessarily upgrade CRDs automatically; verify the installed schema
   retains the new status/configuration fields.
2. Upgrade the operator and compatible HAProxy reloader/report protocol.
   Legacy/missing process-bound reports block draining rather than weakening
   verification. Pod-template migration still requires its own rollout.
3. The first reconciliation automatically converts legacy flat checkpoints.
   Migration validates identity using uncached reads and verifies the persisted
   schema round-trip. That pass performs no DELETE, replica reduction or
   finalizer release.

Legacy `Prepared` resumes fresh HAProxy/work verification. `RemovingHost`
preserves uncertain removal intent. Legacy `DeletingPod` preserves exact
reduction intent and recognizes an already-applied reduction without another
decrement. Invalid, pruned or unwritable records are preserved and surfaced
as errors, not silently reset.

There is no supported downgrade to the old binary during an active
new-format operation. Resolve active operations before planning rollback;
do not assume legacy fields make new operations understandable to old code.

## Read-only diagnostics

Management API host status identifies dynamic hosts through
`status-properties.status-detail.is-dynamic.value`. Cross-reference the
ID/FQDN and group relation with the group listing and Kubernetes UID;
presence alone is not proof of health or drain.

Using a protected local credential store and trusted TLS origin:

```sh
curl --anyauth --netrc --get "$MANAGE_URL/manage/v2/hosts" \
  --data-urlencode "group-id=$GROUP_NAME" \
  --data-urlencode 'view=status' --data-urlencode 'format=json'

curl --anyauth --netrc --get "$MANAGE_URL/manage/v2/requests" \
  --data-urlencode "group-id=$GROUP_NAME" \
  --data-urlencode "host-id=$HOST_ID" --data-urlencode 'format=json'

curl --anyauth --netrc --get "$MANAGE_URL/manage/v2/hosts/$HOST_ID" \
  --data-urlencode 'view=status' --data-urlencode 'format=json'

curl --anyauth --netrc --get "$MANAGE_URL/manage/v2/servers/TaskServer" \
  --data-urlencode "group-id=$GROUP_NAME" \
  --data-urlencode "host-id=$HOST_ID" \
  --data-urlencode 'view=status' --data-urlencode 'format=json'
```

`MANAGE_URL` normally uses port 8002. Do not put credentials in command lines
or artifacts. Host records are under
`host-status-list.status-list-items.status-list-item`; request totals are
under `request-default-list.list-summary.total-requests.value`, with listed
entries and their `item-properties.request-state.value` under `list-items`.
Treat IDs as strings and avoid logging request bodies/text.

Task Server counters are under `server-status.status-properties`. Inspect
`queue-size.value`, `threads.value` and `host-detail[].requests-count.value`,
not `queue-limit` or `max-threads`. Verify the response contains exactly the
selected host and group, not a group-wide aggregate. These diagnostics alone
are not the production drain predicate: fresh identity, Kubernetes and HAProxy
checks are also required.

## Validation boundaries

Unit/schema coverage includes old/new checkpoint preservation, automatic
migration, defaults/ranges, independent targets, missing/stale proxy proof,
busy/malformed workload, identity replacement, timeout/retry/cancellation,
uncertain DELETE/replica outcomes, PVC ownership and finalizer preservation.
Affected packages are exercised with the race detector; controller predicates
are tested without invoking envtest.

A live test on `ml-test` in namespace `ml` verified PVC-backed `enode` scale
2 -> 1 -> 2 with controlled read-only queries. HAProxy excluded the target
and waited for its old worker without restarting the proxy pod. The operator
then held replicas while MarkLogic reported an active request, removed only
`enode-1` after zero-work verification, and retained its PVC and membership.
Scale-up reused the same PVC, volume and host ID; both replicas and proxy routing
recovered, and unrelated pods were unchanged.

Automated cluster-scoped E2E scenarios now cover PVC and emptyDir retirement,
busy requests, nonzero queued/executing tasks, timeout with explicit retry,
and pre-commit cancellation. Use `make e2e-test-dynamic-drain` or its `-local`
wrapper; Jenkins exposes the fresh Minikube `dynamic-drain` selector. See
[test instructions](../../test/README.md#dynamic-graceful-teardown).
Compilation/registration are checked, but these new scenarios have not yet
been executed against a cluster. Task counters were zero during the earlier
live test; it does not demonstrate draining a task backlog. Automated runtime
validation, reload-overlap fault scenarios and uncertain live outcomes still
need exercising before production rollout.

Manual deletion, eviction, rolling updates, group/cluster deletion, node
failure and force operations are not requests for planned graceful drain.
If the exact active target is already terminating before its replica patch,
including during a timeout, cancellation or after authorization, the operator
persists `status.dynamic.drain.unplannedTermination: true` and emits a Warning.
Fresh identity and PVC-retention checks still apply; live/replacement pods
cannot use this exception. EmptyDir membership is removed (or exact absence
confirmed); PVC-backed ordinary scale-in retains membership and claims.
The operator finishes the bound single reduction and releases only its own
finalizer, preserving other finalizers and waiting for pod disappearance.
No retry token or lowered desired count is required; a later scale-up restores
requested capacity. This degraded cleanup skips the graceful timeout,
HAProxy and work gates, marks observations unknown and never declares
`DynamicDrainReady=True`. Completion does not claim successful routing cleanup
or a graceful drain. A finalizer cannot prevent containers from stopping once
deletion begins.
