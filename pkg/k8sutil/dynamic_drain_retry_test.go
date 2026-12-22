// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"errors"
	"fmt"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func expireDrainAttempt(h *drainHarness) {
	h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
		d.Deadline = &metav1.Time{Time: time.Now().Add(-time.Minute)}
	})
}

// A new request between authorization and the patch pauses the reduction.
// Follow the same operation through the next reconciles, including retries.
func TestDynamicDrainRevokedPVCContinuation(t *testing.T) {
	for _, desired := range []int32{1, 2, 3} {
		for _, mode := range []string{"quiet", "deadline", "host changed", "UID changed", "termination", "more work"} {
			t.Run(fmt.Sprintf("desired=%d/%s", desired, mode), func(t *testing.T) {
				h, step, resize := reversalHarness(t, true)
				for i := 0; i < 8 && h.drain().Phase != marklogicv1.DynamicDrainPhaseDeletingPod; i++ {
					step()
				}
				original := h.drain()
				if original.Checkpoint == nil || original.Checkpoint.AuthorizedAt == nil || h.replicas() != 2 {
					t.Fatal("expected the original authorization before the replica patch")
				}
				h.ml.requests = 1
				step()
				if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseWaitingForWork || d.Checkpoint.AuthorizedAt != nil || h.replicas() != 2 {
					t.Fatalf("fresh work did not revoke permission: %+v", d)
				}
				pod := &corev1.Pod{}
				if err := h.client.Get(t.Context(), client.ObjectKey{Namespace: drainTestNamespace, Name: original.Target.PodName}, pod); err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "deadline":
					expireDrainAttempt(h)
				case "host changed":
					h.ml.members[1].HostID = "2001"
				case "UID changed":
					h.deletePod(pod.Name)
					pod.UID, pod.ResourceVersion = "new-pod", ""
					if err := h.client.Create(t.Context(), pod); err != nil {
						t.Fatal(err)
					}
				}
				// In the drift cases, block while the desired count is still
				// one, then issue the retry together with the new intent.
				drift := mode == "UID changed" || mode == "host changed"
				if drift || mode == "deadline" {
					step()
					if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseBlocked || d.Target != original.Target {
						t.Fatalf("did not block on drift/expiry: %+v", d)
					}
					requestReversalRetry(t, h)
				}
				resize(desired)
				for range 4 {
					step()
				}
				d := h.drain()
				t.Logf("after renewed work: phase=%s reason=%s target=%s/%s restore=%t replicas=%d", d.Phase, d.Reason,
					d.Target.PodUID, d.Target.HostID, d.TrafficRestoreAuthorized, h.replicas())
				if d.Target != original.Target || d.OperationID != original.OperationID || d.TrafficRestoreAuthorized ||
					h.replicas() != 2 || reversalTargetRouted(t, h) || len(h.ml.removed) != 0 {
					t.Fatal("committed target was restored, replaced or retired with work still running")
				}
				if d.Checkpoint == nil || d.Checkpoint.AuthorizedAt != nil || d.Checkpoint.ReplicasFrom != 2 || d.Checkpoint.ReplicasTo != 1 ||
					drainReadyCondition(d).Reason != "RetirementCommitted" {
					t.Fatalf("lost the original reduction or reused permission: %+v", d.Checkpoint)
				}
				if drift {
					if d.Attempt != 2 || d.Reason != drainReasonIdentityChanged || d.Phase != marklogicv1.DynamicDrainPhaseBlocked {
						t.Fatalf("retry did not remain blocked: %+v", d)
					}
					return
				}
				if d.Phase != marklogicv1.DynamicDrainPhaseWaitingForWork || mode == "deadline" && d.Attempt != 2 {
					t.Fatalf("did not keep waiting for work: %+v", d)
				}
				if mode == "termination" {
					if err := h.client.Delete(t.Context(), pod); err != nil {
						t.Fatal(err)
					}
				} else {
					h.ml.requests = 0
					if mode == "more work" {
						step()
						h.ml.queued = 1
						step()
						if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseWaitingForWork || d.Checkpoint.AuthorizedAt != nil || h.replicas() != 2 {
							t.Fatalf("work not checked again before fresh authorization: %+v", d)
						}
						h.ml.queued = 0
					}
				}
				finishRetainedReduction(t, h, step, pod, desired, mode == "termination")
			})
		}
	}
}

func finishRetainedReduction(t *testing.T, h *drainHarness, step func(), pod *corev1.Pod, desired int32, terminating bool) {
	t.Helper()
	for i := 0; i < 10 && h.replicas() == 2; i++ {
		step()
	}
	d := h.drain()
	if h.replicas() != 1 || d.Target.PodUID != string(pod.UID) || d.Target.HostID != "1001" || d.TrafficRestoreAuthorized ||
		d.Checkpoint == nil || d.Checkpoint.AuthorizedAt == nil || d.Checkpoint.ReplicasFrom != 2 || d.Checkpoint.ReplicasTo != 1 {
		t.Fatalf("single reduction missing: replicas=%d drain=%+v", h.replicas(), d)
	}
	if !terminating {
		if err := h.client.Delete(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4 && h.drain().Phase != marklogicv1.DynamicDrainPhaseCompleted; i++ {
		step()
	}
	if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseCompleted || d.UnplannedTermination != terminating ||
		h.replicas() != 1 || len(h.ml.removed) != 0 || len(h.ml.members) != 2 {
		t.Fatalf("retirement did not complete safely: %+v", d)
	}
	step()
	if h.replicas() != desired {
		t.Fatalf("replicas=%d after completion, want %d", h.replicas(), desired)
	}
}

func TestDynamicDrainUncommittedRetention(t *testing.T) {
	for _, desired := range []int32{1, 2, 3} {
		t.Run(fmt.Sprintf("desired=%d", desired), func(t *testing.T) {
			h, step, resize := reversalHarness(t, true)
			for i := 0; i < 8 && h.drain().Phase != marklogicv1.DynamicDrainPhaseRetiringHost; i++ {
				step()
			}
			// retire records Retain before checking the clock and ordinal.
			// Expiration there leaves no evidence of a replica authorization.
			h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
				now := metav1.Now()
				d.Checkpoint.MembershipConfirmedAt = &now
			})
			expireDrainAttempt(h)
			step()
			d := h.drain()
			if d.Reason != drainReasonTimedOut || d.Checkpoint.AuthorizedAt != nil || d.Checkpoint.ReplicasFrom != 0 || h.replicas() != 2 {
				t.Fatalf("expected a timeout before the first authorization: %+v", d)
			}
			resize(desired)
			if desired == 1 {
				h.ml.requests = 1
				requestReversalRetry(t, h)
			}
			for range 5 {
				step()
			}
			if desired == 1 {
				if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseWaitingForWork || d.Attempt != 2 || d.Checkpoint != nil || h.replicas() != 2 {
					t.Fatalf("uncommitted retry did not repeat the checks: %+v", d)
				}
			} else if h.drain().Phase != marklogicv1.DynamicDrainPhaseCancelled || !reversalTargetRouted(t, h) || h.replicas() != desired {
				t.Fatalf("pre-authorization cancellation failed: %+v", h.drain())
			}
			if drainReadyCondition(d).Reason == "RetirementCommitted" {
				t.Fatal("retention alone was reported as a commitment")
			}
		})
	}
}

func TestDynamicDrainPendingTimeoutRetry(t *testing.T) {
	for _, desired := range []int32{1, 2, 3} {
		for _, mode := range []string{"ready", "late", "termination", "replacement", "wrong owner", "host changed", "conflict", "first terminating"} {
			t.Run(fmt.Sprintf("desired=%d/%s", desired, mode), func(t *testing.T) {
				h, step, resize, pod := retainedReversalHarness(t)
				expireDrainAttempt(h)
				step()
				d := h.drain()
				if d.Reason != drainReasonTimedOut || d.ResumePhase != marklogicv1.DynamicDrainPhasePending || d.Target.PodUID != "" {
					t.Fatalf("expected timeout before the first Pod arrived: %+v", d)
				}
				target := d.Target
				switch mode {
				case "wrong owner":
					pod.OwnerReferences[0].UID = "wrong"
				case "host changed":
					h.ml.members[1].HostID = "2001"
				case "conflict":
					h.ml.members = append(h.ml.members, h.ml.members[1])
				}
				requestReversalRetry(t, h)
				resize(desired)
				if mode == "late" {
					step()
					if d := h.drain(); d.Attempt != 2 || d.Target != target || d.TrafficRestoreAuthorized || h.replicas() != 2 {
						t.Fatalf("retry changed the missing target: %+v", d)
					}
				}
				if err := h.client.Create(t.Context(), pod); err != nil {
					t.Fatal(err)
				}
				if mode == "first terminating" {
					if err := h.client.Delete(t.Context(), pod); err != nil {
						t.Fatal(err)
					}
				}
				step()
				switch mode {
				case "wrong owner", "host changed", "conflict", "first terminating":
					for range 3 {
						step()
					}
					if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseBlocked || d.Target != target || d.UnplannedTermination ||
						d.TrafficRestoreAuthorized || h.replicas() != 2 || reversalTargetRouted(t, h) || len(h.ml.removed) != 0 {
						t.Fatalf("unverified target was accepted: %+v", d)
					}
					return
				}
				target.PodUID = string(pod.UID)
				if d := h.drain(); d.Attempt != 2 || d.Target != target || d.TrafficRestoreAuthorized || h.replicas() != 2 || reversalTargetRouted(t, h) {
					first := d.Target.PodUID
					for range 4 {
						step()
					}
					d = h.drain()
					t.Fatalf("retry first recorded UID %q, want %q. Later phase=%s reason=%s uid=%q replicas=%d", first, target.PodUID, d.Phase, d.Reason, d.Target.PodUID, h.replicas())
				}
				if mode == "replacement" {
					h.deletePod(pod.Name)
					pod.UID, pod.ResourceVersion = "another", ""
					if err := h.client.Create(t.Context(), pod); err != nil {
						t.Fatal(err)
					}
					for range 4 {
						step()
					}
					if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseBlocked || d.Target != target || d.Attempt != 2 ||
						d.TrafficRestoreAuthorized || reversalTargetRouted(t, h) || h.replicas() != 2 {
						t.Fatalf("replacement was adopted: %+v", d)
					}
					return
				}
				if mode == "termination" {
					if err := h.client.Delete(t.Context(), pod); err != nil {
						t.Fatal(err)
					}
				}
				if desired == 1 || mode == "termination" {
					finishRetainedReduction(t, h, step, pod, desired, mode == "termination")
				} else {
					for range 5 {
						step()
					}
					if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseCancelled || d.Target != target || !reversalTargetRouted(t, h) || h.replicas() != desired {
						t.Fatalf("healthy cancellation did not recover after retry: %+v", d)
					}
				}
			})
		}
	}
}

func TestDynamicDrainPausedReductionToZero(t *testing.T) {
	for _, mode := range []string{"ordinary", "stale cancellation", "invalid range"} {
		t.Run(mode, func(t *testing.T) {
			h := newDrainHarness(t, 1, 0, true)
			h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 6)
			original := h.drain().Target
			h.ml.queued = 1
			h.pass()
			h.setDesired(1)
			if mode != "ordinary" {
				h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
					d.Phase, d.TrafficRestoreAuthorized = marklogicv1.DynamicDrainPhaseCancelling, true
					if mode == "invalid range" {
						d.Checkpoint.ReplicasFrom = 2
					}
				})
			}
			if ordinal, excluded := DynamicDrainExcludedOrdinal(h.group()); !excluded || ordinal != 0 {
				t.Fatal("stale restoration authorization must not expose a committed target")
			}
			h.pass()
			d := h.drain()
			if d.Target != original || d.TrafficRestoreAuthorized || d.Checkpoint.AuthorizedAt != nil || h.replicas() != 1 {
				t.Fatalf("paused reduction changed: %+v", d)
			}
			if mode == "invalid range" {
				if d.Phase != marklogicv1.DynamicDrainPhaseBlocked || d.Reason != drainReasonStatusIncomplete {
					t.Fatalf("invalid replica range not blocked: %+v", d)
				}
				return
			}
			if d.Phase != marklogicv1.DynamicDrainPhaseWaitingForWork || d.Checkpoint.ReplicasFrom != 1 || d.Checkpoint.ReplicasTo != 0 {
				t.Fatalf("lost 1-to-0 reduction: %+v", d)
			}
			h.ml.queued = 0
			h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 5)
			h.pass()
			h.pass()
			if h.replicas() != 0 || h.drain().Target != original || len(h.ml.removed) != 0 {
				t.Fatal("expected exactly one retained reduction to zero")
			}
		})
	}
}

func TestDynamicDrainPendingRetryBindingConflict(t *testing.T) {
	h, step, _, pod := retainedReversalHarness(t)
	expireDrainAttempt(h)
	step()
	requestReversalRetry(t, h)
	if err := h.client.Create(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	h.failNext = func(obj client.Object) error {
		if g, ok := obj.(*marklogicv1.MarklogicGroup); ok && dynamicDrainRecord(g).Target.PodUID != "" {
			h.failNext = nil
			return apierrors.NewConflict(marklogicv1.GroupVersion.WithResource("marklogicgroups").GroupResource(), g.Name, errors.New("stale binding"))
		}
		return nil
	}
	step()
	if d := h.drain(); h.failNext != nil || d.Attempt != 1 || d.Target.PodUID != "" || d.LastHandledRetryToken != "" || h.replicas() != 2 {
		t.Fatalf("failed write consumed retry or changed target: %+v", d)
	}
	step()
	if d := h.drain(); d.Attempt != 2 || d.Target.PodUID != string(pod.UID) || d.LastHandledRetryToken == "" || h.replicas() != 2 {
		t.Fatalf("retry and UID were not persisted together: %+v", d)
	}
	finishRetainedReduction(t, h, step, pod, 1, false)
}
