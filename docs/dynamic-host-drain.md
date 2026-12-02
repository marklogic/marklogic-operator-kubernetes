# Dynamic host graceful drain

When the replica count of a dynamic group (`markLogicGroups[]` with `isDynamic: true`) is lowered, the operator retires dynamic hosts through a planned scale-in. For each host it stops new HAProxy traffic, waits for the host's work to finish and retires its MarkLogic membership. Only then does it delete the pod. Hosts are processed one at a time, starting with the highest ordinal.

The drain is fail closed: if the operator cannot verify that a host is excluded from HAProxy and idle, it keeps the pod running. A timeout blocks the scale-in; it never deletes the pod.

## How a planned scale-in proceeds

1. **Hold.** The StatefulSet keeps its current replica count. The operator records the target pod, its UID, its MarkLogic host ID and a deadline under `status.dynamic.drain` on the dynamic `MarklogicGroup`.
2. **Exclude from HAProxy.** The target is removed from the HAProxy configuration, which the hot-reload mechanism applies to every HAProxy replica. The operator waits until every HAProxy pod runs that configuration and no worker of an earlier configuration that could still hold a connection to the target remains. This step does not apply when HAProxy is disabled or the group is excluded from HAProxy.
3. **Wait for work.** Through the bootstrap host, the operator polls the target's running requests, including executing Task Server tasks, and its queued Task Server tasks. It waits until all are zero. An offline host or an incomplete response is never treated as idle.
4. **Retire membership.** For the default `EmptyDir` storage, the host is removed from the MarkLogic cluster. For PVC-backed dynamic groups, the host stays registered so that its PVC can be reused when the group scales up again. A StatefulSet whose `persistentVolumeClaimRetentionPolicy.whenScaled` is `Delete` blocks the scale-in.
5. **Delete one pod.** The StatefulSet is reduced by exactly one replica. After the pod is gone and its routes are removed, the operation is `Completed`. If further scale-in is requested, the next host starts.

## Configuration

```yaml
spec:
  markLogicGroups:
  - name: dynamic
    isDynamic: true
    replicas: 3
    dynamic:
      tokenDuration: PT15M
      drainTimeoutSeconds: 300      # 10–86400, default 300
      drainPollIntervalSeconds: 5   # 1–60, default 5
```

`drainTimeoutSeconds` bounds one attempt. It is captured when an attempt starts, so changing it affects the next attempt. While work is running, the operator polls every `drainPollIntervalSeconds`. It retries transient failures with jittered exponential backoff of up to 30 seconds, without exceeding the deadline.

The App Servers that dynamic hosts serve must be available on those hosts. Monitoring uses the bootstrap host's Management API (port 8002) and App-Services `/v1/eval` (port 8000) with the cluster admin credential; E-nodes do not need port 8000.

## Observing a scale-in

```sh
kubectl get marklogicgroup <dynamic-group> -o jsonpath='{.status.dynamic.drain}'
kubectl get events --field-selector involvedObject.kind=MarklogicGroup,involvedObject.name=<dynamic-group>
```

`status.dynamic.drain` shows the operation ID, attempt, target, phase (`Pending`, `DrainingHAProxy`, `WaitingForWork`, `RetiringHost`, `DeletingPod`, `Completed`, `Blocked`, `Cancelling` or `Cancelled`), HAProxy and MarkLogic observations, and the last error. Counters that cannot be observed are omitted rather than reported as zero.

The group also carries these conditions:

| Condition | Meaning |
| --- | --- |
| `DynamicDrainInProgress` | `True` while an operation is active, including when it is blocked. |
| `DynamicDrainBlocked` | `True` when a required check failed, could not be verified or timed out. Waiting for running work is not blocked. |
| `DynamicDrainReady` | `True` only while fresh checks have verified that the target is excluded and idle and its retirement has not yet started. `Unknown` when evidence is unavailable. |

The `MarklogicCluster` carries `DynamicScaleInBlocked`, which is `True` while any dynamic group's scale-in is blocked.

Events (`DynamicDrainStarted`, `DynamicHAProxyDrained`, `DynamicDrainWaitingForWork`, `DynamicDrainReady`, `DynamicHostRetired`, `DynamicPodDeletionAuthorized`, `DynamicDrainCompleted`, and a Warning for each failure reason) are emitted on phase changes, not on every poll. Events are best effort; the status is authoritative.

## Blocked operations, retry and cancellation

Most failures, such as an unreachable bootstrap host or an HAProxy replica that has not applied the configuration yet, are retried automatically until the deadline. Two reasons need an action:

- `DynamicDrainTimedOut`: the deadline passed. The pod keeps running and remains excluded from HAProxy.
- `DynamicDrainIdentityChanged`: the target pod, StatefulSet or MarkLogic host was replaced while the scale-in was in progress.

To start a new attempt with a new deadline, set the retry annotation on the dynamic `MarklogicGroup` to the operation ID and a new token:

```sh
OP=$(kubectl get marklogicgroup <dynamic-group> -o jsonpath='{.status.dynamic.drain.operationId}')
kubectl annotate marklogicgroup <dynamic-group> marklogic.progress.com/drain-retry="$OP/$(date +%s)" --overwrite
```

A token is used once. Retrying never forces deletion; the new attempt repeats any check that has not yet been confirmed.

To cancel, raise the replica count on the `MarklogicCluster` again. Before the host is retired, the operator verifies that the pod is the same, ready and joined host. It then restores HAProxy routing and marks the operation `Cancelled`. Once retirement has been committed, the operator first finishes deleting that pod and then scales up through the regular join path.

## Limitations

- The drain controls HAProxy-routed traffic only. Clients that connect to a host directly, other proxies and internal work can still submit work after zero work was observed, so zero disruption cannot be guaranteed without additional routing controls.
- A host that is offline or whose work cannot be observed cannot be drained, and its scale-in stays blocked. If such a host must be removed, delete its pod; the operator then completes the membership cleanup and the replica reduction without drain guarantees and records `DynamicDrainUnplannedTermination`.
- While a scale-in operation is active, other lifecycle work for the same group, such as joining new pods and restart recovery, waits until the operation completes or is cancelled.
- Manual pod deletion, eviction, rolling updates, node failures and group or cluster deletion are not planned scale-ins and are not drained.
