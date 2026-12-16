# Dynamic E-node Teardown: Functional Specification and Operational Reference

## 1. Purpose

Define the functional contract for planned retirement of MarkLogic dynamic
E-nodes managed by the MarkLogic Operator for Kubernetes.

A requested replica reduction must not immediately terminate a pod. The
operator must first exclude the target from operator-managed HAProxy routing,
verify natural completion of existing proxy connections, and verify that the
target's MarkLogic requests and queued/executing tasks are empty. It then applies
the storage-specific membership policy and authorizes one replica reduction.

This specification describes the implemented behavior, not a proposed HAProxy
Runtime API DRAIN/MAINT design. It combines the functional requirements,
implementation contract, operational procedures and validation boundaries in
one reference.

The [drain reconciler](../../pkg/k8sutil/dynamic_drain.go) runs before ordinary
scale-down can change replicas. It persists identity-bound status and uses
uncached Kubernetes reads for safety-critical decisions. See the
[HPA technical guide](../dynamic-enode-hpa-technical.md) and
[application guide](../dynamic-enode-hpa-guide.md) for autoscaling configuration.

Related work:

- [MLE-34723](https://progresssoftware.atlassian.net/browse/MLE-34723)
- [MLE-34722](https://progresssoftware.atlassian.net/browse/MLE-34722)

## 2. Scope

### 2.1 Supported operations

- Planned scale-in of a MarkLogic 12+ dynamic group.
- Cluster-owned and standalone dynamic `MarklogicGroup` resources.
- Manual replica reductions and reductions requested by an opted-in Kubernetes HPA.
- Sequential multi-replica reductions, including manual scale-to-zero.
- EmptyDir-backed and PVC-backed dynamic hosts.
- Retry, cancellation and recovery of an interrupted planned retirement.
- Identity-bound degraded cleanup when the active target is externally
  deleted or evicted, without extending graceful-drain guarantees to that event.
- Groups with operator-managed HAProxy, and groups without an applicable
  operator-managed route.

### 2.2 Exclusions and limitations

Static/bootstrap groups, direct StatefulSet edits, manual pod deletion,
eviction, rolling updates, node failure, group/cluster deletion and force
operations are separate lifecycle paths. This specification does not extend
planned scale-in guarantees to those paths.

The workflow does not:

- Kill requests, cancel tasks or forcibly close sessions.
- Force-delete pods or bypass failed safety checks.
- Provide admission control for direct clients, external proxies or internal
  task producers.
- Create application listeners or install HPAs, Metrics Server or metric adapters.
- Guarantee automatic HPA scale-from-zero.
- Guarantee uninterrupted service against every source of work or failure.

A zero-work observation is a point-in-time observation, not a lock preventing
new work. Applications requiring stronger guarantees need additional admission
controls.

## 3. Terminology and replica authority

| Term | Meaning |
| --- | --- |
| Desired replicas | The current count from the authoritative replica writer. |
| Held replicas | StatefulSet replicas retained while the selected target drains. |
| Target | One highest-ordinal pod, bound to its Kubernetes and MarkLogic identities. |
| Retirement | The storage-specific membership decision followed by an authorized replica reduction. |
| Commitment | Persisted membership-removal intent, replica-deletion authorization or identity-bound external-termination cleanup; compensation must not abandon it. |
| Unknown observation | Evidence that is missing, malformed, failed or unverifiable; never equivalent to zero work. |

| Group mode | Authoritative desired count |
| --- | --- |
| Cluster-owned, autoscaling disabled | Parent `spec.markLogicGroups[].replicas`. |
| Cluster-owned, `dynamic.autoscaling.enabled: true` | Child `MarklogicGroup.spec.replicas`; the parent seeds new children and preserves existing child counts. |
| Standalone dynamic group | Its own `spec.replicas`. |

HPA targets the opted-in `MarklogicGroup` through `/scale`, not the parent
cluster or StatefulSet. The HPA chooses capacity; the operator controls safe
realization of that capacity.

During a drain, requested replicas may be lower than the observed pod count.
The `/scale` status count must reflect the owned StatefulSet's observed
replicas, not pretend that the requested reduction has already happened.
Ordinary HPA examples require `minReplicas >= 1`; manual zero remains supported.

## 4. Functional requirements

The HAProxy, zero-work and deadline gates below govern planned retirement.
Section 4.5 defines the degraded-cleanup exception for an already terminating
target; it does not extend graceful-drain guarantees to external deletion.

### 4.1 Operation creation and target identity

| ID | Requirement |
| --- | --- |
| DT-001 | Intercept a dynamic replica reduction before ordinary reconciliation reduces StatefulSet replicas. |
| DT-002 | Create one durable operation for the highest ordinal of the current StatefulSet replica range. |
| DT-003 | Retire exactly one replica per operation; start another operation only after the preceding target completes. |
| DT-004 | Bind the operation to group UID, actual MarkLogic group name, StatefulSet UID, pod name/UID/ordinal/FQDN, host ID when known, storage mode and owning cluster identity when present. |
| DT-005 | Preserve host IDs without floating-point conversion; require exact, unambiguous hostname-to-ID discovery. |
| DT-006 | Reverify ownership, target identity, authoritative replica intent and the expected StatefulSet from/to counts before destructive actions. |
| DT-007 | Do not adopt a replacement pod, StatefulSet, group or rejoined host into a committed operation. |

The recorded parent cluster name/UID identifies the Kubernetes
`MarklogicCluster`. It is not the MarkLogic management cluster name.
Membership removal must resolve the actual MarkLogic cluster independently.

MarkLogic workload checks are target-specific. Busy work on another ordinal
does not itself fail the target's MarkLogic gate. The HAProxy old-worker gate
is broader and can still wait on unrelated established connections.

### 4.2 HAProxy exclusion and natural draining

| ID | Requirement |
| --- | --- |
| DT-008 | Omit ineligible target backends from generated HTTP/TCP configuration and activate the intended configuration through the existing hot-reload protocol. |
| DT-009 | Preserve explicit committed-target exclusions when desired replicas subsequently increase. |
| DT-010 | Verify current configuration hash, generation, reload transaction, serving-pod coverage and UID/process-bound reports. |
| DT-011 | Require zero old workers before membership removal or replica reduction. Configuration activation alone is insufficient. |
| DT-012 | Do not impose a worker lifetime or terminate old workers to complete retirement. |
| DT-013 | Treat missing, stale, conflicting or incomplete proxy evidence as a failed gate. |
| DT-014 | Do not treat a spec change disabling HAProxy or group routing as proof that live proxies have stopped serving. |

Verification requires the intended and committed configuration to agree and
the current reload transaction to be idle. Reports must identify the current
proxy pod UID, transaction and valid worker PID, with verified process evidence.
Successful observations must be no older than 15 seconds and no more than
five seconds in the future. Reports refresh every five seconds and on state
changes.

HTTP/TCP generation omits ordinals above the authoritative requested count.
Explicit operation exclusions also keep committed targets out of routing if
desired replicas increase. Generation reads child status uncached and keeps
reconciling while exclusions exist. The candidate/prepare/commit hot-reload
protocol activates configuration through private Unix sockets.

Retirement requires full expected serving-proxy coverage without rollout
overlap or terminating proxy pods. Any old worker blocks the destructive
boundary, even if its connections are unrelated to the target.

Configuration activation is not connection completion: old workers can still
serve established sessions after their backend disappears from the new
configuration. Generated configuration has no `hard-stop-after`; existing
client/server idle timeouts and external failures still apply. Long-lived
workers may retain resources indefinitely and need monitoring.

Workers started under an older hard-stop policy retain that policy; a new
configuration cannot revoke it. Installing the reloader sidecar or changing a
pod template requires a rollout, separate from configuration-only draining.

Routing may exclude several ordinals outside the desired count at once;
actual pod retirement remains sequential.

For a cluster-owned group, `NotApplicable` requires verified live absence of
HAProxy pods, including terminating pods, and absence of Deployments or
ReplicaSets with nonzero or unspecified replicas capable of recreating them.
If proxies remain, verified configuration exclusion and natural worker
completion are still required.

Disabling cluster-wide HAProxy currently skips proxy reconciliation rather
than deleting existing proxies. Removing its configuration while proxies remain
cannot make retirement safe. Nonzero StatefulSet start ordinals block HAProxy
verification because backend generation does not support them.

A standalone group has no automatically managed parent HAProxy route.
External routing remains the administrator's responsibility.

### 4.3 MarkLogic monitoring contract

All teardown monitoring and membership verification must use the configured
bootstrap Management API on port **8002**, using the existing authentication
and TLS settings. The [workload client](../../pkg/mlmanage/workload.go)
implements these observations.

| Observation | Endpoint |
| --- | --- |
| Target discovery | `GET /manage/v2/hosts?group-id=GROUP&view=status&format=json` |
| Host identity and online state | `GET /manage/v2/hosts/HOST_ID?view=status&format=json` |
| Active requests and states | `GET /manage/v2/requests?group-id=GROUP&host-id=HOST_ID&format=json` |
| Task Server runtime status | `GET /manage/v2/servers/TaskServer?group-id=GROUP&host-id=HOST_ID&view=status&format=json` |
| Name-bound membership verification | `GET /manage/v2/hosts/HOST_FQDN?view=status&format=json` |

| ID | Requirement |
| --- | --- |
| DT-015 | Verify the host's exact ID/FQDN, group relation and `status-properties.status-detail.is-dynamic.value`. Require it online for workload observation. |
| DT-016 | Require structurally consistent request totals, listed counts and returned entries. Use the total across pages; do not report partial state breakdowns as complete. |
| DT-017 | Verify Task Server ID/name/kind, exactly one matching host relation/detail, and the same group ID/name obtained from the host status. |
| DT-018 | Require runtime queue and execution counters to be present and valid unsigned integers; accept JSON numbers and numeric strings. |
| DT-019 | Require all three workload counters to be zero before retiring a present target. |
| DT-020 | Reject duplicate fields, trailing JSON, embedded errors, missing counters and aggregate/unbound status responses. |

The workload predicate is:

```text
activeRequests = request-default-list.list-summary.total-requests.value
queuedTasks = server-status.status-properties.queue-size.value
executingTasks = max(
  server-status.status-properties.threads.value,
  matching server-status.status-properties.host-detail[].requests-count.value
)

empty = activeRequests == 0 AND queuedTasks == 0 AND executingTasks == 0
```

`queue-limit` and `max-threads` are configured capacities and must not be
substituted for runtime counters. No application listener or arbitrary
evaluation privilege is required by this monitoring contract.

Busy work is normal waiting. An offline host, failed authentication,
unavailable API or incomplete response is unknown, not idle.

GET monitoring supports Basic and Digest challenges, including multiple
challenges in one header. Prefer supported Digest challenges. Only the bootstrap
group's path-based routing configuration permits Basic fallback. Use TLS with
a trusted CA to protect Basic credentials. Verify the configured CA and server
DNS identity when a CA Secret is specified. Self-signed compatibility without
a configured CA does not authenticate the server.
Insufficient Management API privileges block draining. Responses/errors are
bounded and sanitized; query text and credentials are not persisted.

### 4.4 Membership and storage policy

| ID | Requirement |
| --- | --- |
| DT-021 | For EmptyDir scale-in, persist removal intent before issuing membership DELETE, then confirm exact absence before reducing replicas. |
| DT-022 | For PVC-backed ordinary scale-in, retain MarkLogic membership, claims, volumes and stored configuration; do not invoke membership removal. |
| DT-023 | Enforce safe PVC retention before reduction and wait for unsafe pod/StatefulSet garbage-collection owner references to disappear. |
| DT-024 | For a never-joined target, require explicit name-bound absence; do not invent a host ID or issue membership DELETE. |
| DT-025 | A generic HTTP 404 must not prove absence. Require an explicit `XDMP-NOSUCHHOST` error response. |
| DT-026 | When a known ID is absent, verify the hostname is also absent; a hostname present under another ID blocks the operation. |

| Storage | Membership policy | Persistent state |
| --- | --- | --- |
| EmptyDir | Remove the bound dynamic host before pod deletion. | Pod-local state is disposable. |
| PVC | Retain registration during ordinary scale-in. | Retain PVC, volume and MarkLogic state for subsequent scale-up. |

PVC retention must cover both StatefulSet `WhenScaled` and `WhenDeleted`.
Referenced claims must exist and not be terminating. Policy values alone are
insufficient: relevant garbage-collection owner references must be absent.
The operator waits for the StatefulSet controller rather than manually stripping
those owner references.

A known host disappearing before recorded removal intent is an identity or
unplanned-lifecycle failure, not successful retirement. For an already
terminating, identity-verified target, fresh exact absence can satisfy degraded
membership cleanup without claiming a graceful drain. After recorded removal
has taken effect, fresh absence replaces workload checks on the removed host.

Whole-cluster restart, lost membership and group-deletion cleanup remain
separate policies; retaining registration is not a guarantee that every later
restart will reuse the original identity. See the
[dynamic-host specification](./Dynamic%20Host.md) for restart/rejoin policy.

### 4.5 Destructive-action authorization and completion

| ID | Requirement |
| --- | --- |
| DT-027 | Reobserve Kubernetes identities, authoritative intent, HAProxy coverage and MarkLogic workload/membership at planned destructive boundaries. Already terminating targets use the identity-bound degraded cleanup exception in DT-033. |
| DT-028 | Recheck the live clock after network observations; expiration during verification must prevent new planned membership removal or replica reduction. It must not strand cleanup of an already terminating target under DT-033. |
| DT-029 | Persist exact `replicasFrom`, `replicasTo` and authorization time before the replica patch. |
| DT-030 | Recover an already-applied but uncertain replica patch without decrementing replicas again. |
| DT-031 | Release only the operator's pod finalizer, preserving unrelated finalizers and verifying the target UID. |
| DT-032 | Wait for actual target pod disappearance and verified routing cleanup before reporting planned completion or selecting another target. Degraded completion under DT-033 must not claim routing verification or graceful draining. |
| DT-033 | For the exact bound target already terminating outside the operator's reduction, emit `DynamicDrainUnplannedTermination`, persist degraded cleanup, perform the storage-specific membership action, apply only the recorded single replica reduction and release only the operator's finalizer. Do not claim a successful graceful drain. |

Persisted observations and success timestamps are diagnostic evidence, never
reusable deletion permission. Status-write or read-back failure must stop
further side effects. The
[fresh action checks](../../pkg/k8sutil/dynamic_drain_safety.go) reobserve the
required gates and identities at destructive boundaries. Optimistic-lock writes
protect status and replica updates.

After an uncertain membership DELETE, verify exact membership before retrying;
confirmed absence can recover an applied DELETE, but an error alone cannot.
For replica updates, accept only the recorded StatefulSet UID and exact from/to
counts. Recover an applied-but-failed response without another decrement.

Post-deletion routing cleanup still requires fresh configuration, identity and
process evidence, but does not require unrelated old workers to finish.
A finalizer does not prevent containers from stopping after Kubernetes deletion
has begun; direct pod deletion is not a supported request for planned drain.

### Externally initiated termination

Deletion or eviction of an active target before the replica patch, including
after authorization, must not permanently hold the ordinal in `Terminating`.
This also applies while the operation is timed out, blocked or cancelling.
Fresh reads must verify the original pod UID and deletion timestamp, pod and
StatefulSet ownership, StatefulSet UID/count, highest ordinal, group/parent
identities and storage policy. Host ID/hostname verification and PVC retention
remain mandatory; replacement identities or unsafe claims still block cleanup.

Persist `unplannedTermination: true` before cleanup side effects. Keep routing
exclusion requested, revoke restoration authorization and report unknown
traffic/work observations rather than zero counters or `DynamicDrainReady=True`.
The graceful-drain deadline and HAProxy/work gates do not apply to this degraded
cleanup: deletion is already underway, so those gates cannot restore the lost
guarantee. EmptyDir removes the bound membership (or confirms exact absence);
PVC-backed ordinary scale-in retains membership and claims. Reuse an existing
authorization and recover an uncertain patch without another decrement.

A raised desired count does not cancel cleanup of a terminating pod. Finish
the bound single reduction first, then let ordinary reconciliation restore
capacity. Preserve unrelated finalizers and wait for actual pod disappearance.
Degraded completion does not require successful HAProxy verification and
explicitly states that graceful draining was not guaranteed.

## 5. State machine

```mermaid
flowchart TD
    S[Authoritative replica decrease] --> P[Pending: persist target and attempt]
    P --> H[DrainingHAProxy: activate exclusion and wait for old workers]
    H --> W[WaitingForWork: verify zero requests and tasks]
    W --> R[RetiringHost: fresh gates and membership policy]
    R --> A[DeletingPod: authorize one reduction and observe outcome]
    A --> C[Completed: target absent and routes cleaned up]
    C --> S
    H --> B[Blocked: preserve target and recovery intent]
    W --> B
    R --> B
    A --> B
    B --> V[Retry eligible recovery phase with fresh checks]
    V --> H
    P --> X[Cancelling: target required again before commitment]
    H --> X
    W --> X
    R --> X
    X --> Y[Cancelled: original healthy host and routes restored]
```

The retry arrow is illustrative: `resumePhase` and the committed checkpoint
determine the actual recovery phase. Cancellation edges apply only before
commitment. After completion, another operation starts if current desired
capacity still requires scale-in; no new user update is required.

| Phase | Required behavior |
| --- | --- |
| `Pending` | Persist operation ID, target, held count, attempt and deadline; keep replicas unchanged. |
| `DrainingHAProxy` | Verify exclusion activation and natural old-worker completion. |
| `WaitingForWork` | Poll the target's active requests and queued/executing tasks. |
| `RetiringHost` | Reverify gates; persist/apply the storage-specific membership intent. |
| `DeletingPod` | Authorize the exact reduction, reconcile uncertain outcomes, release the matching finalizer and wait for deletion/routing cleanup. |
| `Completed` | Retain the terminal record and allow subsequent lifecycle reconciliation. |
| `Blocked` | Preserve target, checkpoint, reason and `resumePhase`; do not bypass failed gates. |
| `Cancelling` | Verify the same healthy joined host and compensate by restoring routing before commitment. |
| `Cancelled` | Record verified compensation with no outstanding deletion. |

## 6. Configuration, timeout and recovery

Configuration belongs in the parent's group entry under `dynamic`, or in a
standalone group's `spec.dynamic`.

```yaml
dynamic:
  drainTimeoutSeconds: 300
  drainPollIntervalSeconds: 5
```

| Field | Default | Valid range |
| --- | --- | --- |
| `drainTimeoutSeconds` | 300 | 10-86400 seconds |
| `drainPollIntervalSeconds` | 5 | 1-60 seconds |
| `autoscaling.enabled` | false | Boolean; opt-in replica authority |

An attempt captures its timeout and persists its deadline across reconciles
and operator restarts. A changed configuration value does not reset an active
deadline. Kubernetes `terminationGracePeriodSeconds` is a separate setting;
it begins at actual pod termination, not at the start of the drain.

Healthy busy work uses the configured poll interval. Transient failures use
jittered exponential backoff capped at 30 seconds and the remaining deadline.
Timeout and identity-change failures latch `Blocked`; other recoverable
failures can resume within the active deadline. An exact, already terminating
target can enter the degraded cleanup exception above without a retry token;
the original identity and storage protections are not waived.

An explicit retry is requested on the child or standalone group through:

```text
marklogic.progress.com/drain-retry: OPERATION_ID/UNIQUE_TOKEN
```

For example:

```sh
OPERATION_ID=$(kubectl -n ml get marklogicgroup "$GROUP_RESOURCE" \
  -o jsonpath='{.status.dynamic.drain.operationId}')
kubectl -n ml annotate marklogicgroup "$GROUP_RESOURCE" \
  "marklogic.progress.com/drain-retry=$OPERATION_ID/$(date +%s)" --overwrite
```

Only a distinct token matching the current blocked operation is consumed,
once. It increments the attempt and refreshes the deadline; it does not weaken
any gate. Pre-commit retry can rediscover identity. Committed recovery preserves
the original target and uncertain removal/reduction intent. Parent
reconciliation preserves the child's annotation and finalizers.

If a retained PVC member has no pod when the operation times out, retry
resumes target selection for the same ordinal and host. The operator verifies
the returning pod's ownership, readiness and membership, then records the UID
before continuing the drain or restoring traffic. A pod already terminating
at first observation cannot supply this binding.

### Cancellation

Increasing the authoritative replica count so that the target is required
again requests cancellation before commitment. The operator must verify the
same ready, joined, online target, authorize route restoration and confirm
fresh proxy evidence before `Cancelled`.

Health or identity failure during restoration revokes authorization and keeps
or reinstates exclusion. A never-joined host cannot be restored as though it
were joined. Unrelated old workers do not block verified cancellation completion.

After commitment, preserve exclusion and finish the recorded retirement first.
Ordinary scale-up then restores capacity. A changed desired count or expired
deadline cannot undo an already accepted DELETE or replica patch.

For retained membership, confirmation alone can precede the first replica
authorization. If new work arrives after authorization and before the patch,
the operator clears `authorizedAt` and the prior drain evidence but retains
`replicasFrom`, `replicasTo` and the target. The count pair records the
commitment. Applying the reduction requires fresh checks and authorization.

## 7. Status, conditions and events

The durable record is `MarklogicGroup.status.dynamic.drain`.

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
counters are absent, not zero. MarkLogic `NotApplicable` is limited to verified
never-joined absence. HAProxy applicability follows the live verification rules
in section 4.2.

| Condition | Contract |
| --- | --- |
| `DynamicDrainInProgress` | A nonterminal operation exists, including blocked/cancelling operations. |
| `DynamicDrainBlocked` | A required gate failed or the deadline expired; busy work alone is not blocked. |
| `DynamicDrainReady` | Fresh gates permit entering retirement; not a reusable deletion token. |
| Parent `DynamicScaleInBlocked` | Summarizes blocked groups; unknown child coverage is not reported as clear. |

After checkpoint consumption, readiness becomes false with
`RetirementCommitted`. Unrelated conditions and dynamic-host readiness must
remain intact. Legacy separate HAProxy/MarkLogic drain conditions must not
retain stale success alongside the unified conditions: the workflow removes
`DynamicHAProxyDrained` and `DynamicMarkLogicDrained` conditions.
`DynamicHostsReady` remains independent. Child watch predicates admit
routing/blocker transitions without reconciling on every counter update.

### Events

Events follow durable transitions and include operation, attempt and target
identity. Counter-only polls must not emit repeated events. Events expire and
are best-effort; status is authoritative.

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
| `DynamicDrainIdentityChanged` | Latch blocked; require explicit retry or cancellation, without abandoning committed identity. An exact already terminating target can enter the degraded-cleanup exception. |
| `DynamicHostRetirementFailed` | Reobserve membership before retrying uncertain removal. |
| `DynamicPodDeletionFailed` | Read exact StatefulSet/pod outcome; never decrement twice. |
| `DynamicDrainPVCNotRetained` | Wait for Retain policies and safe PVC ownership. |
| `DynamicDrainTimedOut` | Latch blocked; require explicit retry or cancellation for planned drain. Never force deletion; an already terminating target can enter degraded cleanup. |
| `DynamicDrainCancellationFailed` | Keep/reinstate exclusion until original membership, health and routing are verified. |
| `DynamicDrainUnplannedTermination` | Warn that graceful draining is not guaranteed. For the exact already terminating target, perform storage-specific membership cleanup, one replica reduction and release only the operator's finalizer. |

An event cannot substitute for a durable checkpoint.

## 8. Restart, upgrade and security requirements

- Resume from the persisted operation/checkpoint after operator restart.
- Reobserve live state before proceeding; do not replay a reduction blindly.
- Install matching native or Helm CRDs before relying on new fields.
- Verify schema round-trips; pruned, malformed or unwritable records are errors.
- Migrate legacy checkpoints without membership DELETE, replica reduction or
  finalizer release in the migration pass.
- Preserve uncertain membership/removal and exact reduction intent during migration.
- Require compatible HAProxy UID/process reports; missing legacy evidence blocks.
- Do not downgrade to an old operator during an active new-format operation.
- Verify bootstrap authentication and CA settings before upgrading Basic-only deployments.
- Bound response sizes and sanitize errors; never persist credentials or query text.
- Do not erase active status or remove finalizers as a recovery shortcut.

### Upgrade and legacy checkpoint migration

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

## 9. Acceptance criteria and verification

| Scenario | Required result |
| --- | --- |
| Idle target, EmptyDir | Verify routing/work, remove only the bound membership, confirm absence, then reduce exactly one replica. |
| Idle target, PVC | Retain membership and original PVC/volume state; retire the pod without membership DELETE. |
| Multiple requested removals | Complete highest-ordinal retirements sequentially; reverify every target. |
| Active request, queued task or executing task | Hold replicas and target identity; continue waiting without destructive action. |
| Nonzero configured capacities with zero work | Treat runtime counters as empty, not capacities as active work. |
| Unavailable/malformed/offline status | Block safe progression; never manufacture zero counters. |
| Group-wide or wrong-host Task Server response | Reject it rather than attributing it to the target. |
| Missing ID with rejoined hostname | Block; do not adopt the new identity or report absence. |
| Generic or incomplete HTTP 404 | Do not treat it as confirmed membership absence. |
| Stale/missing/overlapping proxy reports | Block destructive actions until fresh complete proof is available. |
| Disabled routing with live proxies | Require verified exclusion/worker completion or verified live absence. |
| Deadline expires during observations | Do not start membership removal or replica reduction afterward. |
| DELETE or replica update applied but response uncertain | Observe the bound outcome and recover without unsafe replay or a second decrement. |
| Unsafe PVC owner references | Wait for safe retention before reduction. |
| Pre-commit scale-up | Verify original host health and restored routing, then cancel. |
| Post-commit scale-up | Complete the bound retirement before capacity recovery. |
| Operator restart or explicit retry | Preserve identity and intent; obtain fresh evidence before proceeding. |
| External pod deletion during active drain, timeout, cancellation or between authorization and patch | Emit Warning, persist degraded cleanup, perform the storage-specific action, apply one reduction and release only the operator finalizer; do not claim a graceful drain. |
| Replacement target, changed ownership or unsafe PVC retention | Block side effects; never apply degraded cleanup to a live or replacement identity. |
| HPA scale-down during busy work | `/scale` may show requested one and observed two until safe retirement completes. |
| Non-retiring pods/proxy during ordinary drain | No workflow-induced restart or replacement; preserve unrelated identities. |

Verification evidence for the implementation includes changed-package race
tests, operator build, controller/API coverage for planned retirement and HPA
scale behavior, and compilation/registration of teardown and HPA E2E scenarios.

Unit/schema coverage includes old/new checkpoint preservation, automatic
migration, defaults/ranges, independent targets, missing/stale proxy proof,
busy/malformed workload, identity replacement, timeout/retry/cancellation,
uncertain DELETE/replica outcomes, PVC ownership and finalizer preservation.
Focused envtest coverage also verifies planned deletion after work completes
and externally initiated deletion of a busy target using real API finalizer
semantics and a fake MarkLogic client.

A live test on `ml-test` in namespace `ml` verified PVC-backed `enode` scale
2 -> 1 -> 2 with controlled read-only queries. HAProxy excluded the target
and waited for its old worker without restarting the proxy pod. The operator
then held replicas while MarkLogic reported an active request, removed only
`enode-1` after zero-work verification, and retained its PVC and membership.
Scale-up reused the same PVC, volume and host ID; both replicas and proxy routing
recovered, and unrelated pods were unchanged.

The migrated Management API client was also exercised read-only against both
dynamic hosts in namespace `ml`: 17 GETs, all on port 8002, verified identity,
zero-work observations, group mismatch, explicit absence and rebound-name
controls. No deployment, scaling or synthetic workload was performed by that
check.

The disposable-cluster E2E scenarios assert real busy requests and nonzero
queued/executing tasks, timeout/retry, cancellation, EmptyDir removal and PVC
reuse. They have been compiled, but have not yet been executed against a
cluster. Therefore the idle live REST check is not evidence of a successful
live task-backlog drain. Task counters were also zero during the earlier live
PVC scale test.

Use `make e2e-test-dynamic-drain` or its `-local` wrapper; Jenkins exposes the
fresh Minikube `dynamic-drain` selector. See
[test instructions](../../test/README.md#dynamic-graceful-teardown).
Automated live runtime validation, reload-overlap fault scenarios, broader
restart/failure paths and uncertain live outcomes still need exercising before
production rollout.

Envtest does not supply StatefulSet, HPA or garbage-collection controllers and
cannot replace those live integration scenarios.

## 10. Read-only diagnostics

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
