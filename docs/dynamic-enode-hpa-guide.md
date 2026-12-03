# Autoscaling dynamic E-nodes: application developer guide

Dynamic E-nodes add evaluator capacity without moving data-node forests. A
Kubernetes HPA can request more or fewer E-nodes, while the operator checks
traffic and running/queued work before planned retirement.

## Before you start

Ask your Kubernetes/MarkLogic administrator to provide:

- A matching operator and CRDs that implement group `/scale`, Kubernetes HPA
  and MarkLogic 12+ dynamic-host support.
- A ready, nonzero dynamic group and reachable, authorized bootstrap Management
  API (8002). Teardown monitoring does not require port 8000 or `/v1/eval`.
- An existing App Server for your application in the dynamic MarkLogic group.
  Configure HAProxy routing to match its listener.
- Metrics Server for the CPU example, CPU requests on the selected container,
  capacity/quotas for the maximum replica count, and appropriate HPA permissions.
- Operator-managed HAProxy routing if you need its new-request exclusion.
  Avoid direct connections to individual E-node pods.

This guide covers ordinary HPA with `minReplicas >= 1`. It does not implement
automatic wake-up from zero, install KEDA, or supply queue/latency adapters.
Do not attach an HPA to the StatefulSet, static/bootstrap group or parent
MarklogicCluster.

## 1. Enable the group

The following complete cluster example uses an existing `ml-admin` Secret
configured through your normal secret-management process, and an existing `ml`
namespace/default PVC StorageClass. It is not a patch to apply over another
cluster. Size memory/CPU/storage for your workload and retain your established
image/license/security settings.

```yaml
apiVersion: marklogic.progress.com/v1
kind: MarklogicCluster
metadata:
  name: my-cluster
  namespace: ml
spec:
  image: progressofficial/marklogic-db:12.0.3-ubi9-rootless-2.2.6
  auth:
    secretName: ml-admin
  terminationGracePeriodSeconds: 360
  persistence:
    enabled: true
    size: 10Gi
  markLogicGroups:
    - name: bootstrap
      replicas: 1
      isBootstrap: true
      haproxy:
        enabled: false
    - name: enode
      replicas: 2
      isDynamic: true
      groupConfig:
        name: dynamic
        enableXdqpSsl: true
      persistence:
        enabled: false
        size: 10Gi
      resources:
        requests:
          cpu: "1"
          memory: 4Gi
        limits:
          cpu: "2"
          memory: 8Gi
      dynamic:
        autoscaling:
          enabled: true
        drainTimeoutSeconds: 300
        drainPollIntervalSeconds: 5
  haproxy:
    enabled: true
    replicas: 1
    frontendPort: 8080
    pathBasedRouting: true
    appServers:
      - name: apps
        port: 8000
        targetPort: 8000
        path: /apps
```

For an existing cluster, edit only the relevant group entry in its original
manifest. Preserve all sibling groups and other settings. Parent `replicas: 2`
is the new-child seed; after enabling, the HPA owns the **child** count and the
parent continues applying other configuration. Enabling an existing child
preserves its current count.

Wait for the group's `status.dynamic.phase` to be `Idle` with the expected
joined-ready count, and for `status.selector` to be populated, before creating
the HPA. The HPA target below is the Kubernetes child resource named `enode`,
not its MarkLogic group name `dynamic`.

A standalone dynamic MarklogicGroup uses the same
`spec.dynamic.autoscaling.enabled: true` switch directly on its existing
manifest; it must already have bootstrap/credentials/group configuration.
There is no parent seed or automatic operator-managed HAProxy route in that
case. An external proxy needs its own admission/draining controls.

## 2. Create the HPA

Apply this HPA in the **same namespace** as the child group:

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
    scaleUp:
      stabilizationWindowSeconds: 0
      policies:
        - type: Pods
          value: 1
          periodSeconds: 60
    scaleDown:
      stabilizationWindowSeconds: 300
      policies:
        - type: Pods
          value: 1
          periodSeconds: 60
```

The example measures the operator's `marklogic-server` container so optional
logging sidecars do not need to be included in CPU utilization. A whole-pod
`Resource` utilization metric instead requires CPU requests on every relevant
container. Metrics Server must provide valid samples for ready pods.
The 70% target is a starting point, not a capacity guarantee.

Downscale stabilization reduces flapping; one-pod policies limit changes to the
desired count. Neither replaces the operator's drain checks. Several requested
changes may accumulate while a long-running retirement is still in progress.
Choose a minimum that preserves availability and a maximum the cluster can
actually schedule.

Memory, custom queue depth or latency can be alternative metrics, but custom
and external metrics require an administrator-managed adapter. A MarkLogic
queue check used by the drain controller is **not** automatically an exported
HPA queue metric. KEDA installation and scale-to-zero are outside this guide.

## 3. Observe scaling

```sh
kubectl -n ml get hpa enode
kubectl -n ml describe hpa enode
kubectl -n ml get marklogicgroup enode -o yaml
kubectl get --raw \
  /apis/marklogic.progress.com/v1/namespaces/ml/marklogicgroups/enode/scale
kubectl -n ml get pods -l app.kubernetes.io/instance=enode
```

Scale-up creates/joins new E-nodes and updates routing. During scale-down, the
highest ordinal is excluded from new operator-managed HAProxy traffic; old
connections finish naturally. The operator then requires zero active requests,
queued tasks and executing tasks before the storage-aware retirement action.
Busy work keeps the pod alive. Actual replicas can exceed HPA's desired count
while this happens; inspect `status.dynamic.drain` rather than assuming failure.

EmptyDir retirement removes host membership and loses that pod's ephemeral
files. PVC-backed ordinary scale-in retains host membership and claims for
reuse. Dynamic hosts still do not own persistent forests.

## Application responsibilities

- Route through the configured service/proxy rather than pinning a pod.
- Use sensible query/transaction/connection deadlines. An indefinitely open
  HAProxy session may prevent old-worker completion and hold scale-in.
- Design retry behavior around idempotency; do not blindly retry writes after
  an ambiguous response.
- Avoid submitting new direct/internal work to the retiring host. Proxy
  exclusion cannot stop these producers.
- Do not delete pods, reduce StatefulSet replicas or remove finalizers to
  accelerate scale-down.

After the configured drain timeout, the operation blocks instead of killing
work. Kubernetes termination grace starts later, after deletion is authorized;
it is not extra time added to the drain attempt. Unplanned pod/node failure is
not the same as a controlled, zero-disruption scale-down.

If the active target is deleted or evicted externally, the operator warns
`DynamicDrainUnplannedTermination` and performs identity-verified,
storage-aware cleanup rather than indefinitely holding its finalizer.
PVC-backed scale-in still retains membership and claims; EmptyDir removes
membership. Cleanup completes the single recorded reduction even after a
drain timeout or raised desired count, then normal scaling restores capacity.
This does not guarantee graceful draining; identity or storage-safety failures
can still require administrator intervention. Do not remove finalizers manually.

## Recovery and returning to manual capacity

Escalate `DynamicDrainTimedOut`, identity/authentication failures, missing
metrics or failed reloads to the administrator with the operation ID and
conditions. The [technical runbook](./dynamic-enode-hpa-technical.md) explains
fresh verification and explicit retry.

To stop HPA ownership, first delete the HPA or suspend its managing automation
outside Kubernetes HPA (there is no generic HPA `spec.suspend`). Let outstanding
retirement finish or have the administrator safely cancel it. Then set the
desired manual count and disable autoscaling together on the parent entry.
For standalone groups, disabling preserves the current desired count.

Do not use the parent seed to resize an autoscaled child. Do not have GitOps
continually reapply child `spec.replicas` alongside the HPA. Keep at least one
replica for ordinary HPA; manual scale-to-zero remains available after removing
the HPA, but automated scale-from-zero is not supported by this workflow.

## Test evidence

The automated HPA E2E scenarios drive the real Kubernetes HPA using deterministic
min/max changes and verify busy PVC/EmptyDir retirement. They do not measure CPU
thresholds. See [running tests](../test/README.md) for disposable-cluster commands.
Local compilation is not evidence that these scenarios or this CPU example have
been run against your cluster.
