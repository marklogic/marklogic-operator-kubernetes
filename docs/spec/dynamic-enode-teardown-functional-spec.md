# Functional Spec: Dynamic E-node Teardown

## 1. Purpose

Define the functional contract for planned retirement of MarkLogic dynamic
E-nodes managed by the MarkLogic Operator for Kubernetes.

A requested replica reduction must not immediately terminate a pod. The
operator must first exclude the target from operator-managed HAProxy routing,
verify natural completion of existing proxy connections, and verify that the
target's MarkLogic requests and queued/executing tasks are empty. It then applies
the storage-specific membership policy and authorizes one replica reduction.

This specification describes the implemented behavior, not a proposed HAProxy
Runtime API DRAIN/MAINT design.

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
| Commitment | Persisted membership-removal intent or replica-deletion authorization; compensation must not abandon it. |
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
five seconds in the future.

Retirement requires full expected serving-proxy coverage without rollout
overlap or terminating proxy pods. Any old worker blocks the destructive
boundary, even if its connections are unrelated to the target.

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
and TLS settings.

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
restart will reuse the original identity.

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
further side effects.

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

Only a distinct token matching the current blocked operation is consumed,
once. It increments the attempt and refreshes the deadline; it does not weaken
any gate. Pre-commit retry can rediscover identity. Committed recovery preserves
the original target and uncertain removal/reduction intent.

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

## 7. Status, conditions and events

The durable record is `MarklogicGroup.status.dynamic.drain`.

| Field group | Required information |
| --- | --- |
| Operation | `operationId`, `attempt`, observed generation, requested/held replicas. |
| Target | Group/parent/StatefulSet/pod identities, ordinal, FQDN, host ID and storage mode. |
| Progress | Phase, recovery phase, reason, sanitized message and transition time. |
| Timing | Started time, deadline, timeout, last observation, next retry and retry count. |
| HAProxy | Observation state, configuration hash, serving/confirmed counts and optional old-worker count. |
| MarkLogic | Observation state, host ID and optional active/queued/executing counters. |
| Checkpoint | Membership policy, removal intent, drain/membership confirmation times and exact authorized from/to reduction. |
| Recovery | Last sanitized error, route-restoration authorization, consumed retry token and durable `unplannedTermination` marker. |
| Terminal | Completion time; retain the active or most recent operation, not an unlimited history. |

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
retain stale success alongside the unified conditions.

Events follow durable transitions and include operation, attempt and target
identity. Counter-only polls must not emit repeated events. Events expire and
are best-effort; status is authoritative.

Representative normal reasons include `DynamicDrainStarted`,
`DynamicHAProxyDrained`, `DynamicDrainWaitingForWork`, `DynamicHostRetired`,
`DynamicPodDeletionAuthorized`, `DynamicDrainCompleted`,
`DynamicDrainRetryRequested` and `DynamicDrainCancelled`.

Warning reasons distinguish proxy verification, unavailable/authentication or
incomplete MarkLogic status, identity changes, membership removal, pod deletion,
unsafe PVC retention, timeout, cancellation failure and unplanned termination.
The [drain reference](./dynamic-enode-graceful-drain.md#events) lists the exact
reason strings and recovery actions.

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
- Use configured credentials and existing Basic/Digest and TLS behavior.
- Bound response sizes and sanitize errors; never persist credentials or query text.
- Do not erase active status or remove finalizers as a recovery shortcut.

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

The migrated Management API client was also exercised read-only against both
dynamic hosts in namespace `ml`: 17 GETs, all on port 8002, verified identity,
zero-work observations, group mismatch, explicit absence and rebound-name
controls. No deployment, scaling or synthetic workload was performed by that
check.

The disposable-cluster E2E scenarios assert real busy requests and nonzero
queued/executing tasks, timeout/retry, cancellation, EmptyDir removal and PVC
reuse. They have been compiled, but have not yet been executed against a
cluster. Therefore the idle live REST check is not evidence of a successful
live task-backlog drain.

Envtest does not supply StatefulSet, HPA or garbage-
collection controllers and cannot replace those live integration scenarios.
