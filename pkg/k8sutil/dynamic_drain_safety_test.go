// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"errors"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestDynamicDrainDeadlineExpiresDuringActionObservation(t *testing.T) {
	for _, pvc := range []bool{false, true} {
		name := "membership removal"
		phase := marklogicv1.DynamicDrainPhaseRetiringHost
		if pvc {
			name, phase = "replica reduction", marklogicv1.DynamicDrainPhaseDeletingPod
		}
		t.Run(name, func(t *testing.T) {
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
				timer := time.NewTimer(time.Until(deadline.Time))
				defer timer.Stop()
				<-timer.C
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
		})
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
