// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func TestDynamicDrainTerminatingTargetCleanup(t *testing.T) {
	for _, pvc := range []bool{false, true} {
		for _, stage := range []string{"pending", "proxy blocked", "waiting", "timeout", "cancelling", "authorized", "authorized identity blocked"} {
			t.Run(fmt.Sprintf("pvc=%t/%s", pvc, stage), func(t *testing.T) {
				h := newDrainHarness(t, 2, 1, pvc)
				switch stage {
				case "authorized", "authorized identity blocked":
					h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 8)
					if stage == "authorized identity blocked" {
						h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
							d.Phase, d.ResumePhase, d.Reason = marklogicv1.DynamicDrainPhaseBlocked, marklogicv1.DynamicDrainPhaseDeletingPod, drainReasonIdentityChanged
						})
					}
				case "pending":
					h.runUntil(marklogicv1.DynamicDrainPhasePending, 1)
				default:
					h.ml.requests, h.ml.queued, h.ml.executing = 1, 2, 1
					h.runUntil(marklogicv1.DynamicDrainPhaseWaitingForWork, 4)
					switch stage {
					case "timeout", "proxy blocked":
						h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
							d.Phase, d.ResumePhase, d.Reason = marklogicv1.DynamicDrainPhaseBlocked, marklogicv1.DynamicDrainPhaseWaitingForWork, drainReasonTimedOut
							if stage == "proxy blocked" {
								d.ResumePhase, d.Reason = marklogicv1.DynamicDrainPhaseDrainingHAProxy, drainReasonHAProxyVerificationFailed
							}
							d.Deadline = &metav1.Time{Time: time.Now().Add(-time.Minute)}
						})
					case "cancelling":
						h.setDesired(2)
						h.runUntil(marklogicv1.DynamicDrainPhaseCancelling, 2)
						h.pass()
						if !h.drain().TrafficRestoreAuthorized {
							t.Fatal("expected restoration authorized before external deletion")
						}
					}
				}
				// Neither online work observations nor HAProxy evidence can rescue
				// an already terminating pod. Simulate both being unavailable.
				h.ml.online, h.ml.workErr = false, errors.New("work status unavailable")
				h.ml.afterObserve = func() { t.Fatal("terminating cleanup must not observe work") }
				if err := h.client.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "dynamic-1", Namespace: drainTestNamespace}}); err != nil {
					t.Fatal(err)
				}
				h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 10)
				drain := h.drain()
				if h.replicas() != 1 || !drain.UnplannedTermination || drain.Reason != drainReasonUnplannedTermination ||
					drain.TrafficRestoreAuthorized || drain.Checkpoint.DrainVerifiedAt != nil {
					t.Fatalf("cleanup did not complete as a degraded one-replica reduction: %+v", drain)
				}
				if drainReadyCondition(drain).Status != metav1.ConditionFalse || !strings.Contains(drain.Message, "not guaranteed") {
					t.Fatal("unplanned cleanup must not assert graceful drain success")
				}
				expectedRemovals := 1
				if pvc {
					expectedRemovals = 0
				}
				if len(h.ml.removed) != expectedRemovals || !pvc && h.ml.removed[0] != "1001" {
					t.Fatalf("unexpected storage-specific membership action: %v", h.ml.removed)
				}
				pod := &corev1.Pod{}
				if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-1", Namespace: drainTestNamespace}, pod); !apierrors.IsNotFound(err) {
					t.Fatalf("operator finalizer must allow target deletion: %v", err)
				}
				h.pass()
				if h.replicas() != 1 || len(h.ml.removed) != expectedRemovals {
					t.Fatal("cleanup replay must not decrement replicas or remove membership again")
				}
				if countEvents(h.events(), drainReasonUnplannedTermination) != 1 {
					t.Fatal("expected exactly one unplanned-termination Warning")
				}
			})
		}
	}
}

func TestDynamicDrainTerminationCleanupRejectsChangedIdentity(t *testing.T) {
	for _, changed := range []string{"pod UID", "pod owner", "StatefulSet UID", "replicas", "host ID", "storage", "live pod"} {
		t.Run(changed, func(t *testing.T) {
			h := newDrainHarness(t, 2, 1, false)
			h.ml.requests = 1
			h.runUntil(marklogicv1.DynamicDrainPhaseWaitingForWork, 4)
			if changed != "live pod" {
				if err := h.client.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "dynamic-1", Namespace: drainTestNamespace}}); err != nil {
					t.Fatal(err)
				}
			}
			// Identity mismatches must not select the degraded cleanup path.
			h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
				switch changed {
				case "pod UID":
					d.Target.PodUID = "another-pod"
				case "StatefulSet UID":
					d.Target.StatefulSetUID = "another-sts"
				case "host ID":
					d.Target.HostID = "another-host"
				case "storage":
					d.Target.PVCBacked = true
				}
			})
			if changed == "pod owner" {
				pod := &corev1.Pod{}
				if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-1", Namespace: drainTestNamespace}, pod); err != nil {
					t.Fatal(err)
				}
				pod.OwnerReferences = nil
				if err := h.client.Update(context.Background(), pod); err != nil {
					t.Fatal(err)
				}
			}
			if changed == "replicas" {
				sts := &appsv1.StatefulSet{}
				if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic", Namespace: drainTestNamespace}, sts); err != nil {
					t.Fatal(err)
				}
				*sts.Spec.Replicas = 3
				if err := h.client.Update(context.Background(), sts); err != nil {
					t.Fatal(err)
				}
			}
			for range 3 {
				h.pass()
			}
			expectedReplicas := int32(2)
			if changed == "replicas" {
				expectedReplicas = 3
			}
			if len(h.ml.removed) != 0 || h.replicas() != expectedReplicas || h.drain().UnplannedTermination {
				t.Fatalf("invalid identity or live pod must not authorize degraded cleanup: %+v", h.drain())
			}
			pod := &corev1.Pod{}
			if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-1", Namespace: drainTestNamespace}, pod); err != nil || len(pod.Finalizers) == 0 {
				t.Fatalf("unverified target's finalizer must be untouched: %v", err)
			}
		})
	}
}

func TestDynamicDrainTerminationDuringActionObservation(t *testing.T) {
	h := newDrainHarness(t, 2, 1, true)
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 8)
	h.ml.afterObserve = func() {
		h.ml.afterObserve = nil
		if err := h.client.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "dynamic-1", Namespace: drainTestNamespace}}); err != nil {
			t.Fatal(err)
		}
	}
	h.pass()
	if h.drain().Reason != drainReasonIdentityChanged || h.replicas() != 2 {
		t.Fatal("normal action verification must reject a newly terminating target")
	}
	h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 8)
	if h.replicas() != 1 || !h.drain().UnplannedTermination {
		t.Fatal("subsequent reconciliation must recover the termination despite the identity latch")
	}
}

func TestDynamicDrainTerminationCleanupIgnoresUnavailableProxy(t *testing.T) {
	cluster := drainCluster(true)
	replicas := int32(1)
	cluster.Spec.MarkLogicGroups[0].Replicas = &replicas
	h := newDrainHarness(t, 2, 1, true, cluster)
	group := h.group()
	group.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(cluster, marklogicv1.GroupVersion.WithKind("MarklogicCluster"))}
	if err := h.client.Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	h.runUntil(marklogicv1.DynamicDrainPhaseDrainingHAProxy, 4)
	if h.drain().HAProxy == nil || h.drain().HAProxy.State != marklogicv1.DynamicDrainObservationUnknown {
		t.Fatalf("expected unavailable proxy evidence to hold normal drain: %+v", h.drain())
	}
	h.setDesired(2)
	*cluster.Spec.MarkLogicGroups[0].Replicas = 2
	if err := h.client.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "dynamic-1", Namespace: drainTestNamespace}}); err != nil {
		t.Fatal(err)
	}
	h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 8)
	if h.replicas() != 1 || !h.drain().UnplannedTermination {
		t.Fatal("terminating target cleanup must finish despite proxy failure and raised desired replicas")
	}
}

func TestDynamicDrainTerminationCleanupRecoversAppliedPatch(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.runUntil(marklogicv1.DynamicDrainPhasePending, 1)
	if err := h.client.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "dynamic-1", Namespace: drainTestNamespace}}); err != nil {
		t.Fatal(err)
	}
	patches := 0
	h.afterPatch = func(obj client.Object) error {
		if sts, ok := obj.(*appsv1.StatefulSet); ok && *sts.Spec.Replicas == 1 {
			patches++
			return errors.New("connection lost after replica update")
		}
		return nil
	}
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 6)
	h.pass()
	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) { d.NextRetryAt = nil })
	h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 5)
	if h.replicas() != 1 || patches != 1 || len(h.ml.removed) != 1 {
		t.Fatal("uncertain termination cleanup must not apply membership/reduction twice")
	}
}

func TestDynamicDrainTerminationCleanupRechecksLivePod(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.runUntil(marklogicv1.DynamicDrainPhasePending, 1)
	actual := h.client
	// The phase snapshot says Terminating but the uncached action-boundary
	// read identifies a live pod; the marker alone cannot bypass normal gates.
	oc := &OperatorContext{Ctx: context.Background(), Client: actual, APIReader: actual, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
	pods, err := oc.listDynamicPods()
	if err != nil {
		t.Fatal(err)
	}
	for i := range pods {
		if pods[i].Name == "dynamic-1" {
			now := metav1.Now()
			pods[i].DeletionTimestamp = &now
		}
	}
	members, _ := h.ml.ListGroupHosts(context.Background(), "dynamic")
	oc.reconcileDynamicDrain(h.ml, "ml", "dynamic", 1, pods, members, nil, 1, 1)
	if h.drain().UnplannedTermination || h.replicas() != 2 || len(h.ml.removed) != 0 {
		t.Fatal("cached termination evidence must not authorize live-pod cleanup")
	}
}

func TestDynamicDrainTerminationCleanupPersistsBeforeEffects(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.runUntil(marklogicv1.DynamicDrainPhasePending, 1)
	if err := h.client.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "dynamic-1", Namespace: drainTestNamespace}}); err != nil {
		t.Fatal(err)
	}
	h.failNext = func(client.Object) error { return errors.New("status unavailable") }
	step, _ := h.pass()
	if _, err := step.Output(); err == nil || h.drain().UnplannedTermination || h.replicas() != 2 || len(h.ml.removed) != 0 {
		t.Fatal("failed cleanup checkpoint must not authorize any side effect")
	}
	h.failNext = nil
	h.ml.removeErr = errors.New("management unavailable")
	h.runUntil(marklogicv1.DynamicDrainPhaseRetiringHost, 3)
	h.pass() // Persist removal intent.
	h.pass() // Removal fails; original target remains bound.
	if h.drain().Reason != drainReasonHostRetirementFailed || h.replicas() != 2 {
		t.Fatal("unconfirmed membership removal must retain the finalizer and replica count")
	}
	pod := &corev1.Pod{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-1", Namespace: drainTestNamespace}, pod); err != nil ||
		len(pod.Finalizers) != 1 || pod.Finalizers[0] != dynamicHostCleanupFinalizer {
		t.Fatalf("failed membership cleanup must retain the operator finalizer: %v", err)
	}
	retryAt, retryCount := h.drain().NextRetryAt, h.drain().RetryCount
	h.pass()
	if h.drain().RetryCount != retryCount || !h.drain().NextRetryAt.Equal(retryAt) {
		t.Fatal("termination cleanup must respect transient failure backoff")
	}
	h.ml.removeErr = nil
	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
		d.NextRetryAt = &metav1.Time{Time: time.Now().Add(-time.Second)}
	})
	h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 8)
	if countEvents(h.events(), drainReasonUnplannedTermination) != 1 {
		t.Fatal("recovery must preserve the durable warning marker without duplicating it")
	}
}

func TestDynamicDrainTerminationCleanupRetainsPVCAndOtherFinalizers(t *testing.T) {
	h := newDrainHarness(t, 2, 1, true)
	pod := &corev1.Pod{}
	key := types.NamespacedName{Name: "dynamic-1", Namespace: drainTestNamespace}
	if err := h.client.Get(context.Background(), key, pod); err != nil {
		t.Fatal(err)
	}
	pod.Finalizers = append(pod.Finalizers, "other-controller")
	pod.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-dynamic-1"},
	}}}
	if err := h.client.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-dynamic-1", Namespace: drainTestNamespace,
		UID: "claim-uid", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pod, corev1.SchemeGroupVersion.WithKind("Pod"))}}}
	if err := h.client.Create(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	h.runUntil(marklogicv1.DynamicDrainPhasePending, 1)
	if err := h.client.Delete(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	h.pass()
	if h.drain().Reason != drainReasonPVCNotRetained || h.replicas() != 2 {
		t.Fatal("external deletion does not bypass unsafe PVC ownership")
	}
	claim.OwnerReferences = nil
	if err := h.client.Update(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 5)
	for range 3 {
		h.pass()
	}
	if err := h.client.Get(context.Background(), key, pod); err != nil || len(pod.Finalizers) != 1 || pod.Finalizers[0] != "other-controller" {
		t.Fatalf("cleanup must release only the operator's finalizer: %v", err)
	}
	if h.replicas() != 1 || len(h.ml.removed) != 0 {
		t.Fatal("PVC-backed cleanup must retain membership")
	}
	if err := h.client.Get(context.Background(), client.ObjectKeyFromObject(claim), claim); err != nil || claim.UID != "claim-uid" || claim.DeletionTimestamp != nil {
		t.Fatalf("PVC-backed cleanup must preserve the original claim: %v", err)
	}
	pod.Finalizers = nil
	if err := h.client.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 3)
}

func TestDynamicDrainDeadlineExpiresDuringActionObservation(t *testing.T) {
	for _, pvc := range []bool{false, true} {
		name := "membership removal"
		phase := marklogicv1.DynamicDrainPhaseRetiringHost
		if pvc {
			name, phase = "replica reduction", marklogicv1.DynamicDrainPhaseDeletingPod
		}
		run := func(t *testing.T) {
			h := newDrainHarness(t, 2, 1, pvc)
			h.runUntil(phase, 8)
			if !pvc {
				h.pass()
				if !h.drain().Checkpoint.RemovalRequested || len(h.ml.removed) != 0 {
					t.Fatal("expected persisted removal intent before the membership action")
				}
			}
			deadline := metav1.NewTime(time.Now().Add(2 * time.Second).Truncate(time.Second))
			h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) { d.Deadline = &deadline })
			observed := false
			h.ml.afterObserve = func() {
				observed = true
				if !time.Now().Before(deadline.Time) {
					t.Fatal("observation must start before the deadline")
				}
				// Advance the test clock only inside the observation. A slow
				// setup must not consume the deadline before this callback.
				time.Sleep(time.Until(deadline.Time))
				if !time.Now().Equal(deadline.Time) {
					t.Fatal("observation must finish exactly at the deadline")
				}
			}
			h.pass()
			if !observed {
				t.Fatal("expected fresh workload observation before deadline expiry")
			}
			drain := h.drain()
			if drain.Phase != marklogicv1.DynamicDrainPhaseBlocked || drain.Reason != drainReasonTimedOut || drain.ResumePhase != phase {
				t.Fatalf("expiry during action verification must latch a timeout: %+v", drain)
			}
			if len(h.ml.removed) != 0 || h.replicas() != 2 {
				t.Fatal("expired verification must not remove membership or reduce replicas")
			}
			pod := &corev1.Pod{}
			if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-1", Namespace: drainTestNamespace}, pod); err != nil {
				t.Fatal(err)
			}
			if pod.UID != "dynamic-1-uid" || pod.DeletionTimestamp != nil {
				t.Fatal("expired verification must preserve the original live pod")
			}
			h.ml.afterObserve = nil
			h.pass()
			if h.drain().Phase != marklogicv1.DynamicDrainPhaseBlocked || len(h.ml.removed) != 0 || h.replicas() != 2 {
				t.Fatal("timeout must stay blocked without an explicit retry")
			}
		}
		t.Run(name, func(t *testing.T) { synctest.Test(t, run) })
	}
}

func TestDynamicDrainRechecksIdentityAfterWorkObservation(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.runUntil(marklogicv1.DynamicDrainPhaseRetiringHost, 4)
	h.ml.afterObserve = func() {
		pod := &corev1.Pod{}
		if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-1", Namespace: drainTestNamespace}, pod); err != nil {
			t.Fatal(err)
		}
		pod.UID = "replacement"
		if err := h.client.Update(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
	}
	h.pass()
	if h.drain().Reason != drainReasonIdentityChanged || h.replicas() != 2 || len(h.ml.removed) != 0 {
		t.Fatal("a replacement during observation must invalidate retirement")
	}
}

func TestDynamicDrainProcessesHighestTargetIndependently(t *testing.T) {
	h := newDrainHarness(t, 3, 1, false)
	h.ml.hostWork = map[string]mlmanage.HostWorkload{drainPodFQDN("dynamic-1"): {ActiveRequests: 1}}
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 8)
	h.pass()
	if h.replicas() != 2 || len(h.ml.removed) != 1 || h.ml.removed[0] != "1002" {
		t.Fatal("idle highest target should retire independently of the busy lower host")
	}
	h.deletePod("dynamic-2")
	h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 3)
	h.runUntil(marklogicv1.DynamicDrainPhaseWaitingForWork, 4)
	h.pass()
	if h.drain().Target.PodName != "dynamic-1" || h.replicas() != 2 || len(h.ml.removed) != 1 {
		t.Fatal("the busy lower target must be independently held")
	}
}

func TestDynamicDrainRecoversUncertainMembershipRemoval(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.removeErr, h.ml.removalAppliedWithError = errors.New("connection lost after DELETE"), true
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 8)
	for range 3 {
		h.pass()
	}
	if h.replicas() != 1 || len(h.ml.removed) != 1 {
		t.Fatal("confirmed absence must recover an uncertain DELETE without repeating it")
	}
}

func TestDynamicDrainRecoversAppliedReplicaPatchWithoutAnotherReduction(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 8)
	patches := 0
	h.afterPatch = func(obj client.Object) error {
		if sts, ok := obj.(*appsv1.StatefulSet); ok && *sts.Spec.Replicas == 1 {
			patches++
			return errors.New("connection lost after replica update")
		}
		return nil
	}
	h.pass()
	if h.replicas() != 1 || patches != 1 {
		t.Fatal("replica update must have applied despite the client error")
	}
	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
		d.NextRetryAt = &metav1.Time{Time: time.Now().Add(-time.Second)}
	})
	h.pass()
	h.deletePod("dynamic-1")
	h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 4)
	if h.replicas() != 1 || patches != 1 || len(h.ml.removed) != 1 {
		t.Fatal("recovery must not decrement replicas or remove membership again")
	}
}

func TestDynamicDrainCanRetireNeverJoinedTargetUsingFreshAbsence(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.members = h.ml.members[:1]
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 8)
	h.pass()
	if h.replicas() != 1 || len(h.ml.removed) != 0 {
		t.Fatal("confirmed never-joined target needs no membership DELETE")
	}
}

func TestDynamicDrainCancellationRevokesRestorationForReplacement(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	h.ml.requests = 1
	h.runUntil(marklogicv1.DynamicDrainPhaseWaitingForWork, 4)
	h.setDesired(2)
	h.runUntil(marklogicv1.DynamicDrainPhaseCancelling, 3)
	h.pass()
	if !h.drain().TrafficRestoreAuthorized {
		t.Fatal("healthy original target must authorize restoration")
	}
	pod := &corev1.Pod{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic-1", Namespace: drainTestNamespace}, pod); err != nil {
		t.Fatal(err)
	}
	pod.UID = "replacement"
	if err := h.client.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	h.pass()
	if h.drain().TrafficRestoreAuthorized || h.drain().Phase != marklogicv1.DynamicDrainPhaseBlocked || h.replicas() != 2 {
		t.Fatal("changed identity must revoke restoration without deleting anything")
	}
}

func TestDynamicDrainPreservesPVCsAndOtherFinalizers(t *testing.T) {
	h := newDrainHarness(t, 2, 1, true)
	pod := &corev1.Pod{}
	key := types.NamespacedName{Name: "dynamic-1", Namespace: drainTestNamespace}
	if err := h.client.Get(context.Background(), key, pod); err != nil {
		t.Fatal(err)
	}
	pod.Finalizers = append(pod.Finalizers, "other-controller")
	pod.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-dynamic-1"},
	}}}
	if err := h.client.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: "data-dynamic-1", Namespace: drainTestNamespace, UID: "claim-uid",
		Annotations:     map[string]string{"configuration": "retained"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID}},
	}}
	if err := h.client.Create(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	sts := &appsv1.StatefulSet{}
	if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic", Namespace: drainTestNamespace}, sts); err != nil {
		t.Fatal(err)
	}
	sts.Spec.PersistentVolumeClaimRetentionPolicy = &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
		WhenScaled:  appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
		WhenDeleted: appsv1.DeletePersistentVolumeClaimRetentionPolicyType,
	}
	if err := h.client.Update(context.Background(), sts); err != nil {
		t.Fatal(err)
	}
	h.runUntil(marklogicv1.DynamicDrainPhaseBlocked, 4)
	if h.replicas() != 2 || len(h.ml.removed) != 0 {
		t.Fatal("unsafe PVC ownership must hold retirement")
	}
	if err := h.client.Get(context.Background(), client.ObjectKeyFromObject(sts), sts); err != nil {
		t.Fatal(err)
	}
	if sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled != appsv1.RetainPersistentVolumeClaimRetentionPolicyType ||
		sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenDeleted != appsv1.RetainPersistentVolumeClaimRetentionPolicyType {
		t.Fatal("both retention policies must be Retain")
	}
	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
		d.NextRetryAt = &metav1.Time{Time: time.Now().Add(-time.Second)}
	})
	h.pass()
	if h.drain().Phase != marklogicv1.DynamicDrainPhaseBlocked || h.replicas() != 2 {
		t.Fatal("Retain policy alone is insufficient until unsafe owner references disappear")
	}
	claim.OwnerReferences = nil
	if err := h.client.Update(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
		d.NextRetryAt = &metav1.Time{Time: time.Now().Add(-time.Second)}
	})
	h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 8)
	h.pass()
	h.pass()
	if err := h.client.Get(context.Background(), key, pod); err != nil {
		t.Fatal(err)
	}
	if len(pod.Finalizers) != 1 || pod.Finalizers[0] != "other-controller" {
		t.Fatal("only the operator's cleanup finalizer may be released")
	}
	h.deletePod("dynamic-1")
	h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 3)
	if err := h.client.Get(context.Background(), client.ObjectKeyFromObject(claim), claim); err != nil ||
		claim.UID != "claim-uid" || claim.Annotations["configuration"] != "retained" || len(h.ml.removed) != 0 {
		t.Fatal("PVC identity, configuration and retained host membership must survive")
	}
}
