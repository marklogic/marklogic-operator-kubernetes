// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"fmt"
	"slices"
	"testing"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Complete real drain passes against the fake API, including the StatefulSet
// deleting each Pod after its replica count changes. All higher IDs stay listed.
func drainPVCReplicasToOne(t *testing.T, current int32) *drainHarness {
	t.Helper()
	h := newDrainHarness(t, current, 1, true)
	for ordinal := current - 1; ordinal > 0; ordinal-- {
		key := client.ObjectKey{Name: fmt.Sprintf("dynamic-%d", ordinal), Namespace: drainTestNamespace}
		pod := &corev1.Pod{}
		if err := h.client.Get(t.Context(), key, pod); err != nil {
			t.Fatal(err)
		}
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: "data-" + key.Name, Namespace: key.Namespace, UID: pod.UID + "-claim",
		}}
		if err := h.client.Create(t.Context(), claim); err != nil {
			t.Fatal(err)
		}
		pod.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim.Name},
		}}}
		if err := h.client.Update(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
		for pass := 0; pass < 12 && h.replicas() > ordinal; pass++ {
			reconcileMemberCleanupForTest(t, h)
		}
		if h.replicas() != ordinal || h.drain().Checkpoint.MembershipAction != membershipActionRetain {
			t.Fatalf("did not reach the authorized PVC reduction to %d: %+v", ordinal, h.drain())
		}
		if err := h.client.Delete(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			reconcileMemberCleanupForTest(t, h)
		}
		if h.drain().Phase != marklogicv1.DynamicDrainPhaseCompleted || len(h.ml.removed) != 0 {
			t.Fatalf("unexpected PVC retirement: %+v", h.drain())
		}
	}
	return h
}

func TestDynamicRetainedMembersAllowCleanup(t *testing.T) {
	t.Run("lower terminating Pod", func(t *testing.T) {
		h := newDrainHarness(t, 2, 1, true)
		// Re-enter with an already reduced StatefulSet, no active drain,
		// and an even higher ordinal retained from a previous reduction.
		sts := &appsv1.StatefulSet{}
		key := client.ObjectKey{Namespace: drainTestNamespace, Name: "dynamic"}
		if err := h.client.Get(t.Context(), key, sts); err != nil {
			t.Fatal(err)
		}
		*sts.Spec.Replicas = 1
		if err := h.client.Update(t.Context(), sts); err != nil {
			t.Fatal(err)
		}
		h.ml.members = append(h.ml.members, mlmanage.GroupHost{Name: drainPodFQDN("dynamic-2"), HostID: "1002"})
		key.Name = "dynamic-1"
		pod := &corev1.Pod{}
		if err := h.client.Get(t.Context(), key, pod); err != nil {
			t.Fatal(err)
		}
		if err := h.client.Delete(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
		wait := reconcileMemberCleanupForTest(t, h)
		if err := h.client.Get(t.Context(), key, pod); !apierrors.IsNotFound(err) || wait <= 0 ||
			len(h.ml.removed) != 0 || len(h.ml.members) != 3 {
			t.Fatalf("retained ordinal masked cleanup: podError=%v wait=%s removed=%v", err, wait, h.ml.removed)
		}
	})
	t.Run("group deletion", func(t *testing.T) {
		h := drainPVCReplicasToOne(t, 3)
		startGroupDeletionForCleanup(t, h)
		for range 4 {
			reconcileMemberCleanupForTest(t, h)
		}
		key := client.ObjectKey{Namespace: drainTestNamespace, Name: "dynamic"}
		if err := h.client.Get(t.Context(), key, &marklogicv1.MarklogicGroup{}); !apierrors.IsNotFound(err) ||
			!slices.Equal(h.ml.removed, []string{"1002", "1001", "1000"}) || len(h.ml.members) != 0 {
			t.Fatalf("group deletion did not retire all members: error=%v removed=%v", err, h.ml.removed)
		}
	})
}

func TestDynamicRetainedMembersDoNotBlockDesiredPod(t *testing.T) {
	for _, count := range []int32{2, 3} {
		for _, mode := range []string{"short", "conflict", "join", "no status", "restart", "stable"} {
			t.Run(fmt.Sprintf("from=%d/%s", count, mode), func(t *testing.T) {
				h := drainPVCReplicasToOne(t, count)
				routed := dynamicMembershipRouteForTest(t, h)
				reconcileMemberCleanupForTest(t, h)
				if !routed() {
					t.Fatal("initial backend missing after completed drain")
				}
				original := append([]mlmanage.GroupHost(nil), h.ml.members...)
				calls, wantCalls := 0, 0
				h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
				h.ml.joinFn = func(name, _ string) error {
					if name != original[0].Name {
						t.Fatalf("unexpected init for retained member %s", name)
					}
					calls++
					h.ml.members = append([]mlmanage.GroupHost(nil), original...)
					return nil
				}
				switch mode {
				case "short", "conflict":
					duplicate := original[0]
					if mode == "short" {
						duplicate.Name = "dynamic-0"
					} else {
						duplicate.HostID = "other"
					}
					h.ml.members = append(h.ml.members, duplicate)
					for range 2 {
						wait := reconcileMemberCleanupForTest(t, h)
						s := h.group().Status.Dynamic
						if wait <= 0 || s.Phase == dynamicPhaseIdle || s.ReadyReplicas != 0 || routed() || calls != 0 {
							t.Fatalf("lost recheck: wait=%s phase=%s ready=%d routed=%t init=%d", wait, s.Phase, s.ReadyReplicas, routed(), calls)
						}
					}
					h.ml.members = original
				case "join", "no status":
					// The desired Pod has no previous membership. The retained
					// members must not consume its scale-up pass.
					var rows []marklogicv1.DynamicHostStatus
					if mode == "join" {
						for _, row := range h.group().Status.Dynamic.Hosts {
							if row.PodName != "dynamic-0" {
								rows = append(rows, row)
							}
						}
					}
					setDynamicHostRecords(t, h, rows...)
					h.ml.members = original[1:]
					wantCalls = 1
				case "restart":
					originalCleanup := DynamicPVCRestartCleanup
					t.Cleanup(func() { DynamicPVCRestartCleanup = originalCleanup })
					checks := 0
					DynamicPVCRestartCleanup = func(_ *OperatorContext, pod *corev1.Pod) (bool, error) {
						if pod.Name != "dynamic-0" {
							t.Fatalf("attempted restart cleanup on retained Pod %s", pod.Name)
						}
						checks++
						return checks == 2, nil
					}
					h.ml.members = original[1:]
					if wait := reconcileMemberCleanupForTest(t, h); wait <= 0 || checks != 1 || calls != 0 || routed() {
						t.Fatalf("restart cleanup lost or bypassed: wait=%s checks=%d init=%d", wait, checks, calls)
					}
					wantCalls = 1
				}
				for range 3 {
					wait := reconcileMemberCleanupForTest(t, h)
					s := h.group().Status.Dynamic
					if wait != 0 || s.ReadyReplicas != 1 || s.Phase != dynamicPhaseIdle || !routed() ||
						calls != wantCalls || len(h.ml.removed) != 0 || h.replicas() != 1 || len(h.ml.members) != int(count) {
						t.Fatalf("desired Pod did not converge: wait=%s phase=%s ready=%d routed=%t init=%d removed=%v", wait, s.Phase, s.ReadyReplicas, routed(), calls, h.ml.removed)
					}
					for _, member := range original[1:] {
						name := hostnameToPodName(member.Name)
						row, found := findDynamicHostStatusByPod(s.Hosts, name)
						if !found || row.State != dynamicHostStateRetained || row.HostID != member.HostID || routableDynamicMember(row) {
							t.Fatalf("retained member lost or exposed: %+v", row)
						}
						pvc := &corev1.PersistentVolumeClaim{}
						key := client.ObjectKey{Namespace: drainTestNamespace, Name: "data-" + name}
						if err := h.client.Get(t.Context(), key, pvc); err != nil || string(pvc.UID) != name+"-uid-claim" || pvc.DeletionTimestamp != nil {
							t.Fatalf("retained claim %s changed: %v", name, err)
						}
					}
				}
			})
		}
	}
}
