// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// A stale status ID can return NoSuchHost indefinitely while the real member
// remains in the list.
type cleanupMembershipClient struct{ *drainML }

func (m cleanupMembershipClient) RemoveDynamicHost(ctx context.Context, cluster, id string) error {
	for _, host := range m.members {
		if host.HostID == id && id != "" {
			return m.drainML.RemoveDynamicHost(ctx, cluster, id)
		}
	}
	m.removed = append(m.removed, id)
	return errors.New("XDMP-NOSUCHHOST")
}

func TestDynamicCleanupRequiresUniqueLiveMember(t *testing.T) {
	host := func(name, id string) mlmanage.GroupHost {
		return mlmanage.GroupHost{Name: name, HostID: id, Online: true}
	}
	fqdn := drainPodFQDN("dynamic-0")
	for _, deleting := range []bool{false, true} {
		for _, tc := range []struct {
			name    string
			members []mlmanage.GroupHost
			want    string
		}{
			{"current", []mlmanage.GroupHost{host(fqdn, "2000")}, "2000"},
			{"unchanged", []mlmanage.GroupHost{host(fqdn, "1000")}, "1000"},
			{"short", []mlmanage.GroupHost{host("dynamic-0", "2000")}, "2000"},
			{"missing", []mlmanage.GroupHost{host(fqdn, "")}, ""},
			{"blank", []mlmanage.GroupHost{host(fqdn, "   ")}, ""},
			{"two IDs", []mlmanage.GroupHost{host(fqdn, "1000"), host(fqdn, "2000")}, ""},
			{"short and long", []mlmanage.GroupHost{host("dynamic-0", "2000"), host(fqdn, "1000")}, ""},
			{"missing second", []mlmanage.GroupHost{host(fqdn, "2000"), host(fqdn, "")}, ""},
			{"one ID on two hosts", []mlmanage.GroupHost{host(fqdn, "2000"), host(drainPodFQDN("dynamic-1"), "2000")}, ""},
			{"other namespace", []mlmanage.GroupHost{host("dynamic-0.dynamic.other.svc.cluster.local", "2000")}, ""},
		} {
			t.Run(fmt.Sprintf("deleting=%t/%s", deleting, tc.name), func(t *testing.T) {
				h := newDrainHarness(t, 0, 0, false)
				old := legacyJoinedHostForTest(t)
				old.PodUID, old.MemberPodUID = "gone", "gone"
				setDynamicHostRecords(t, h, old)
				h.ml.members = append([]mlmanage.GroupHost(nil), tc.members...)
				if deleting {
					startGroupDeletionForCleanup(t, h)
				}
				for range 2 {
					reconcileMemberCleanupForTest(t, h)
				}
				if tc.want == "" {
					g := h.group()
					if len(h.ml.removed) != 0 || len(h.ml.members) != len(tc.members) || g.Status.Dynamic.Reason != dynamicReasonRemoveFailed ||
						(deleting && !controllerutil.ContainsFinalizer(g, dynamicGroupCleanupFinalizer)) {
						t.Fatalf("unverified removal: removed=%v members=%v status=%+v", h.ml.removed, h.ml.members, g.Status.Dynamic)
					}
					// Once an unambiguous live view returns, cleanup can resume.
					h.ml.members = []mlmanage.GroupHost{host(fqdn, "verified")}
					reconcileMemberCleanupForTest(t, h)
					reconcileMemberCleanupForTest(t, h)
					tc.want = "verified"
				}
				assertMemberCleanupComplete(t, h, deleting, tc.want)
			})
		}
	}
}

func TestDynamicGroupDeletionSkipsHistoryOnlyOrdinals(t *testing.T) {
	for _, state := range []string{dynamicHostStateJoined, dynamicHostStateFailed, dynamicHostStateRejoinPending} {
		t.Run(state, func(t *testing.T) {
			h := newDrainHarness(t, 0, 3, false)
			old := legacyJoinedHostForTest(t)
			high := old
			high.PodName, high.Hostname, high.HostID, high.State = "dynamic-2", drainPodFQDN("dynamic-2"), "high", state
			setDynamicHostRecords(t, h, old, high)
			h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, HostID: old.HostID, Online: true}}
			// A normal recovery pass still needs the absent ordinal's history.
			reconcileMemberCleanupForTest(t, h)
			if row, found := findDynamicHostStatusByPod(h.group().Status.Dynamic.Hosts, high.PodName); !found || row.HostID != "high" || len(h.ml.removed) != 0 {
				t.Fatal("ordinary recovery lost the higher ordinal's host identity")
			}
			startGroupDeletionForCleanup(t, h)
			reconcileMemberCleanupForTest(t, h)
			reconcileMemberCleanupForTest(t, h)
			assertMemberCleanupComplete(t, h, true, old.HostID)
		})
	}
}

func TestDynamicGroupDeletionWithLivePods(t *testing.T) {
	for _, pvc := range []bool{false, true} {
		for _, members := range []int{2, 3} {
			t.Run(fmt.Sprintf("pvc=%t/members=%d", pvc, members), func(t *testing.T) {
				h := newDrainHarness(t, 3, 3, pvc)
				h.ml.members = h.ml.members[:members]
				high := &corev1.Pod{}
				key := client.ObjectKey{Namespace: drainTestNamespace, Name: "dynamic-2"}
				if err := h.client.Get(t.Context(), key, high); err != nil {
					t.Fatal(err)
				}
				const other = "example.org/keep"
				controllerutil.AddFinalizer(high, other)
				if err := h.client.Update(t.Context(), high); err != nil {
					t.Fatal(err)
				}

				// The StatefulSet and all its Pods can outlive the Group's
				// cleanup. The highest ordinal may never have joined.
				groupKey := client.ObjectKeyFromObject(h.group())
				startGroupDeletionForCleanup(t, h)
				for range 3 {
					if reconcileMemberCleanupForTest(t, h) <= 0 || !controllerutil.ContainsFinalizer(h.group(), dynamicGroupCleanupFinalizer) {
						t.Fatal("group cleanup must recheck membership before releasing its finalizer")
					}
				}
				want := []string{"1002", "1001", "1000"}[3-members:]
				if !slices.Equal(h.ml.removed, want) || len(h.ml.members) != 0 {
					t.Fatalf("removed %v, want %v, remaining %v", h.ml.removed, want, h.ml.members)
				}
				reconcileMemberCleanupForTest(t, h)
				if err := h.client.Get(t.Context(), groupKey, &marklogicv1.MarklogicGroup{}); !apierrors.IsNotFound(err) {
					t.Fatalf("group finalizer not released: %v", err)
				}
				if h.replicas() != 3 {
					t.Fatal("group cleanup changed the StatefulSet")
				}
				for i := range 3 {
					key.Name = fmt.Sprintf("dynamic-%d", i)
					pod := &corev1.Pod{}
					if err := h.client.Get(t.Context(), key, pod); err != nil || pod.DeletionTimestamp != nil ||
						controllerutil.ContainsFinalizer(pod, dynamicHostCleanupFinalizer) || (i == 2 && !controllerutil.ContainsFinalizer(pod, other)) {
						t.Fatalf("unexpected cleanup of %s: finalizers=%v err=%v", key.Name, pod.Finalizers, err)
					}
				}
			})
		}
	}
}

func TestDynamicGroupDeletionRechecksUnmarkedPod(t *testing.T) {
	h := newDrainHarness(t, 2, 2, false)
	startGroupDeletionForCleanup(t, h)
	reconcileMemberCleanupForTest(t, h)
	h.ml.listErr = errors.New("temporary membership query failure")
	if reconcileMemberCleanupForTest(t, h) <= 0 || !slices.Equal(h.ml.removed, []string{"1001"}) {
		t.Fatal("a failed listing must not authorize further cleanup")
	}
	h.ml.listErr = nil

	// A new listing, not the missing Pod finalizer or a historical ID,
	// determines whether the higher ordinal still needs cleanup.
	high := mlmanage.GroupHost{Name: drainPodFQDN("dynamic-1"), Online: true}
	h.ml.members = append(h.ml.members, high)
	for _, id := range []string{"", "2001"} {
		h.ml.members[1].HostID = id
		if id != "" {
			h.ml.members = append(h.ml.members, mlmanage.GroupHost{Name: "dynamic-1", HostID: "duplicate"})
		}
		if reconcileMemberCleanupForTest(t, h) <= 0 || !slices.Equal(h.ml.removed, []string{"1001"}) {
			t.Fatalf("bypassed uncertain high ordinal: %v", h.ml.removed)
		}
	}
	h.ml.members = h.ml.members[:2]
	h.ml.removeErr = errors.New("temporary removal failure")
	if reconcileMemberCleanupForTest(t, h) <= 0 || !slices.Equal(h.ml.removed, []string{"1001", "2001"}) || len(h.ml.members) != 2 {
		t.Fatal("failed removal must retain both members and retry")
	}
	h.ml.removeErr = nil
	for range 2 {
		reconcileMemberCleanupForTest(t, h)
	}
	if !slices.Equal(h.ml.removed, []string{"1001", "2001", "2001", "1000"}) || len(h.ml.members) != 0 {
		t.Fatalf("cleanup did not resume in order: %v", h.ml.removed)
	}
}

func TestDynamicCleanupPlannedDrainChecksLiveMember(t *testing.T) {
	for _, mode := range []string{"current", "ambiguous", "missing", "shared ID"} {
		t.Run(mode, func(t *testing.T) {
			h := newDrainHarness(t, 2, 1, false)
			old := legacyJoinedHostForTest(t)
			old.PodName, old.Hostname, old.HostID = "dynamic-1", drainPodFQDN("dynamic-1"), "old"
			setDynamicHostRecords(t, h, old)
			switch mode {
			case "ambiguous":
				h.ml.members = append(h.ml.members, mlmanage.GroupHost{Name: old.Hostname, HostID: "other", Online: true})
			case "missing":
				h.ml.members[1].HostID = ""
			case "shared ID":
				h.ml.members[0].HostID = h.ml.members[1].HostID
			}
			for range 9 {
				reconcileMemberCleanupForTest(t, h)
				if d := h.drain(); d != nil && (d.Phase == marklogicv1.DynamicDrainPhaseBlocked || d.Phase == marklogicv1.DynamicDrainPhaseDeletingPod) {
					break
				}
			}
			d := h.drain()
			if d == nil || h.replicas() != 2 {
				t.Fatal("expected a recorded drain with replicas held")
			}
			if mode == "current" {
				if d.Phase != marklogicv1.DynamicDrainPhaseDeletingPod || len(h.ml.removed) != 1 || h.ml.removed[0] != "1001" {
					t.Fatalf("expected verified retirement, phase=%s removed=%v", d.Phase, h.ml.removed)
				}
			} else if d.Phase != marklogicv1.DynamicDrainPhaseBlocked || len(h.ml.removed) != 0 {
				t.Fatalf("unverified drain removal: phase=%s removed=%v", d.Phase, h.ml.removed)
			}
		})
	}
}

func TestDynamicReplacementRequiresVerifiedHostName(t *testing.T) {
	for _, phase := range []string{"before", "after", "immediate"} {
		for _, name := range []string{"dynamic-0", drainPodFQDN("dynamic-0"), "dynamic-0.dynamic.other.svc.cluster.local"} {
			t.Run(phase+"/"+name, func(t *testing.T) {
				h := newDrainHarness(t, 1, 1, false)
				routed := dynamicMembershipRouteForTest(t, h)
				old := legacyJoinedHostForTest(t)
				old.PodUID, old.MemberPodUID = "previous", "previous"
				setDynamicHostRecords(t, h, old)
				recreateDynamicPodForTest(t, h, "replacement", true, true)
				valid := name == old.Hostname || name == old.PodName
				id := "2000"
				if phase == "before" {
					id = old.HostID
				}
				list := func() { h.ml.members = []mlmanage.GroupHost{{Name: name, HostID: id, Online: true}} }
				h.ml.members = nil
				calls := 0
				h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
				h.ml.joinFn = func(_, _ string) error {
					calls++
					if phase == "immediate" {
						list()
						return nil
					}
					return errors.New("dynamic host init POST /admin/v1/init: EOF")
				}
				wantCalls := 0
				if phase != "before" {
					wantCalls = 1
					reconcileMemberCleanupForTest(t, h)
				}
				list()
				reconcileMemberCleanupForTest(t, h)
				s := h.group().Status.Dynamic
				joined := valid && phase != "before"
				removed := valid && phase == "before"
				if (s.ReadyReplicas == 1) != joined || routed() != joined || calls != wantCalls ||
					removed != (len(h.ml.removed) == 1) || (removed && h.ml.removed[0] != id) ||
					(!removed && len(h.ml.removed) != 0) || dynamicPodMarkedDeleted(t, h, "replacement") {
					t.Fatalf("name=%s ready=%d route=%t removed=%v init=%d", name, s.ReadyReplicas, routed(), h.ml.removed, calls)
				}
				if !valid {
					// Contradictory evidence is not an empty membership list.
					reconcileMemberCleanupForTest(t, h)
					if routed() || len(h.ml.removed) > 0 || calls != wantCalls {
						t.Fatal("retried or routed while the name was ambiguous")
					}
					h.ml.members[0].Name = old.Hostname
					reconcileMemberCleanupForTest(t, h)
					if phase == "before" && (len(h.ml.removed) != 1 || h.ml.removed[0] != old.HostID) ||
						phase != "before" && !routed() {
						t.Fatalf("verified member did not recover: removed=%v phase=%s", h.ml.removed, phase)
					}
				}
			})
		}
	}
}

func TestDynamicCleanupTerminatingRetry(t *testing.T) {
	for _, mode := range []string{"resolved", "no token", "wrong operation", "used token", "still ambiguous", "no ID", "different hostname",
		"host check absent", "bound host changed", "changed after binding", "Pod UID", "StatefulSet UID", "owner", "storage"} {
		t.Run(mode, func(t *testing.T) {
			h := newDrainHarness(t, 2, 1, false)
			if mode != "bound host changed" {
				h.ml.members = append(h.ml.members, mlmanage.GroupHost{Name: "dynamic-1", HostID: "conflict", Online: true})
			}
			reconcileMemberCleanupForTest(t, h)
			original := h.drain()
			if original.Target.PodUID == "" || (original.Target.HostID != "") != (mode == "bound host changed") {
				t.Fatalf("wrong target selection: %+v", original.Target)
			}
			pod := &corev1.Pod{}
			key := client.ObjectKey{Namespace: drainTestNamespace, Name: original.Target.PodName}
			if err := h.client.Get(t.Context(), key, pod); err != nil {
				t.Fatal(err)
			}
			if mode == "owner" {
				pod.OwnerReferences = nil
				if err := h.client.Update(t.Context(), pod); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.client.Delete(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			if mode != "still ambiguous" {
				h.ml.members = h.ml.members[:2]
			}
			switch mode {
			case "bound host changed":
				h.ml.members[1].HostID = "2001"
			case "different hostname":
				h.ml.members[1].Name = "dynamic-1.dynamic.other.svc.cluster.local"
			case "host check absent":
				// A short name in the list alone is insufficient. HostPresent
				// must independently confirm the full target identity.
				h.ml.members[1].Name = "dynamic-1"
			case "no ID":
				h.ml.members[1].HostID = ""
			}
			reconcileMemberCleanupForTest(t, h)
			d := h.drain()
			if d.Phase != marklogicv1.DynamicDrainPhaseBlocked || d.Reason != drainReasonIdentityChanged || len(h.ml.removed) != 0 {
				t.Fatalf("expected an identity block while terminating: %+v", d)
			}
			h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
				switch mode {
				case "Pod UID":
					d.Target.PodUID = "other"
				case "StatefulSet UID":
					d.Target.StatefulSetUID = "other"
				case "storage":
					d.Target.PVCBacked = true
				case "used token":
					d.LastHandledRetryToken = d.OperationID + "/verify"
				}
			})
			before := h.drain().Target
			token := d.OperationID + "/verify"
			if mode == "wrong operation" {
				token = "other/verify"
			}
			if mode != "no token" {
				g := h.group()
				g.Annotations = map[string]string{DynamicDrainRetryAnnotation: token}
				if err := h.client.Update(t.Context(), g); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "resolved" {
				h.failNext = func(client.Object) error { return errors.New("binding write failed") }
				step, _ := h.pass()
				if _, err := step.Output(); err == nil || h.drain().Target != before || h.drain().LastHandledRetryToken != "" ||
					h.replicas() != 2 || len(h.ml.removed) != 0 {
					t.Fatal("failed binding write authorized cleanup or consumed the token")
				}
				h.failNext = nil
			}
			for i := 0; i < 10; i++ {
				reconcileMemberCleanupForTest(t, h)
				d = h.drain()
				if i == 0 && (len(h.ml.removed) != 0 || h.replicas() != 2) {
					t.Fatal("retirement occurred before persisting a verified binding")
				}
				if i == 0 && mode == "changed after binding" {
					before.HostID = "1001"
					h.ml.members[1].HostID = "2001"
				}
				if d.Phase == marklogicv1.DynamicDrainPhaseCompleted {
					break
				}
			}
			err := h.client.Get(t.Context(), key, pod)
			if mode != "resolved" {
				if err != nil || !controllerutil.ContainsFinalizer(pod, dynamicHostCleanupFinalizer) || h.replicas() != 2 ||
					len(h.ml.removed) != 0 || d.Target != before || d.Phase != marklogicv1.DynamicDrainPhaseBlocked {
					t.Fatalf("unverified rebind: phase=%s target=%+v removed=%v podError=%v", d.Phase, d.Target, h.ml.removed, err)
				}
				return
			}
			before.HostID = "1001"
			if d.Phase != marklogicv1.DynamicDrainPhaseCompleted || !d.UnplannedTermination || d.Attempt != 2 ||
				d.LastHandledRetryToken != token || d.Target != before || !apierrors.IsNotFound(err) || h.replicas() != 1 ||
				len(h.ml.removed) != 1 || h.ml.removed[0] != "1001" {
				t.Fatalf("retry did not finish verified cleanup: phase=%s attempt=%d id=%q removed=%v podError=%v", d.Phase, d.Attempt, d.Target.HostID, h.ml.removed, err)
			}
		})
	}
}

func TestDynamicCleanupDuplicateRecheck(t *testing.T) {
	for _, pvc := range []bool{false, true} {
		for _, name := range []string{"dynamic-0", drainPodFQDN("dynamic-0"), "dynamic-0.dynamic.other.svc.cluster.local"} {
			t.Run(fmt.Sprintf("pvc=%t/%s", pvc, name), func(t *testing.T) {
				h := newDrainHarness(t, 1, 1, pvc)
				routed := dynamicMembershipRouteForTest(t, h)
				reconcileMemberCleanupForTest(t, h)
				if !routed() {
					t.Fatal("expected an initial backend")
				}
				h.ml.members = append(h.ml.members, mlmanage.GroupHost{Name: name, HostID: "other", Online: true})
				for range 2 {
					wait := reconcileMemberCleanupForTest(t, h)
					s := h.group().Status.Dynamic
					if wait <= 0 || s.Phase == dynamicPhaseIdle || s.ReadyReplicas != 0 || routed() || len(h.ml.removed) != 0 {
						t.Fatalf("conflicting member listing: wait=%s phase=%s ready=%d routed=%t removed=%v", wait, s.Phase, s.ReadyReplicas, routed(), h.ml.removed)
					}
				}
				// Only the management listing changes. No Kubernetes event triggers this pass.
				h.ml.members = h.ml.members[:1]
				reconcileMemberCleanupForTest(t, h)
				s := h.group().Status.Dynamic
				if s.ReadyReplicas != 1 || s.Phase != dynamicPhaseIdle || !routed() || len(h.ml.removed) != 0 {
					t.Fatalf("unique member did not return to service: %+v", s)
				}
			})
		}
	}
}

func TestDynamicCleanupOutOfRangeHistoryPreservesRecheck(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			routed := dynamicMembershipRouteForTest(t, h)
			records := []marklogicv1.DynamicHostStatus{{
				PodName: "dynamic-1", Hostname: drainPodFQDN("dynamic-1"), HostID: "1001",
				State: dynamicHostStateFailed, IdentityHistory: &marklogicv1.DynamicHostIdentityHistory{Exhausted: true},
			}}
			if restart {
				row := legacyJoinedHostForTest(t)
				row.PodUID, row.MemberPodUID = "dynamic-0-uid", "dynamic-0-uid"
				records = append(records, row)
			}
			setDynamicHostRecords(t, h, records...)
			h.ml.members = []mlmanage.GroupHost{{Name: records[0].Hostname, HostID: "1001", Online: true}}
			calls := 0
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
			h.ml.joinFn = func(name, _ string) error {
				if name != drainPodFQDN("dynamic-0") {
					t.Fatalf("unexpected init for %s", name)
				}
				calls++
				return errors.New("dynamic host init POST /admin/v1/init: EOF")
			}
			for range 3 {
				wait := reconcileMemberCleanupForTest(t, h)
				s := h.group().Status.Dynamic
				row, _ := findDynamicHostStatusByPod(s.Hosts, "dynamic-0")
				if wait <= 0 || row.PendingInit == nil || calls != 1 || len(h.ml.removed) != 0 || s.ReadyReplicas != 0 || routed() {
					t.Fatalf("lost desired ordinal timer: wait=%s init=%d pending=%t removed=%v reason=%s", wait, calls, row.PendingInit != nil, h.ml.removed, s.Reason)
				}
			}
			h.ml.members = []mlmanage.GroupHost{{Name: drainPodFQDN("dynamic-0"), HostID: "1000", Online: true}}
			reconcileMemberCleanupForTest(t, h)
			if h.group().Status.Dynamic.ReadyReplicas != 1 || !routed() || calls != 1 || len(h.ml.removed) != 0 {
				t.Fatal("desired ordinal did not recover after its membership was confirmed")
			}
		})
	}
}

func TestDynamicCleanupConflictingCompletion(t *testing.T) {
	for _, name := range []string{"dynamic-1", drainPodFQDN("dynamic-1"), "dynamic-1.dynamic.other.svc.cluster.local"} {
		t.Run(name, func(t *testing.T) {
			h := newDrainHarness(t, 2, 1, false)
			target := h.ml.members[1]
			h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 9)
			h.pass()
			if h.replicas() != 1 || len(h.ml.removed) != 1 {
				t.Fatal("replica reduction was not applied")
			}
			h.deletePod("dynamic-1")
			h.ml.members = append(h.ml.members, target, mlmanage.GroupHost{Name: name, HostID: "other", Online: true})
			for _, count := range []int{3, 3, 2} {
				h.ml.members = h.ml.members[:count]
				wait := reconcileMemberCleanupForTest(t, h)
				d := h.drain()
				if wait <= 0 || d.CompletedAt != nil || d.Phase == marklogicv1.DynamicDrainPhaseCompleted || len(h.ml.removed) != 1 {
					t.Fatalf("absence not verified: members=%d wait=%s phase=%s removed=%v", count, wait, d.Phase, h.ml.removed)
				}
			}
			// A renamed row still carries the exact ID we retired.
			h.ml.members[1].Name = drainPodFQDN("dynamic-2")
			if wait := reconcileMemberCleanupForTest(t, h); wait <= 0 || h.drain().CompletedAt != nil || len(h.ml.removed) != 1 {
				t.Fatal("completed while the retired ID was still listed")
			}
			h.ml.members = h.ml.members[:1]
			reconcileMemberCleanupForTest(t, h)
			if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseCompleted || d.CompletedAt == nil || len(h.ml.removed) != 1 {
				t.Fatalf("did not complete after verified absence: %+v", d)
			}
		})
	}
}

func startGroupDeletionForCleanup(t *testing.T, h *drainHarness) {
	t.Helper()
	g := h.group()
	controllerutil.AddFinalizer(g, dynamicGroupCleanupFinalizer)
	if err := h.client.Update(t.Context(), g); err != nil {
		t.Fatal(err)
	}
	if err := h.client.Delete(t.Context(), g); err != nil {
		t.Fatal(err)
	}
}

func reconcileMemberCleanupForTest(t *testing.T, h *drainHarness) time.Duration {
	t.Helper()
	g := h.group()
	oc := &OperatorContext{Ctx: t.Context(), Client: h.client, MarklogicGroup: g, Recorder: h.recorder, ReqLogger: log.Log}
	oc.WorkloadClientFactory = func(mlmanage.ClientOptions) mlmanage.WorkloadClient { return h.ml }
	oc.HostRetirementClientFactory = func(mlmanage.ClientOptions) mlmanage.HostRetirementClient { return h.ml }
	step := oc.reconcileDynamicLifecycle(cleanupMembershipClient{h.ml}, "ml", "dynamic", "PT15M", desiredDynamicReplicas(g))
	if step.Completed() {
		next, err := step.Output()
		if err != nil {
			t.Fatal(err)
		}
		return next.RequeueAfter
	}
	return 0
}

func assertMemberCleanupComplete(t *testing.T, h *drainHarness, deleting bool, want string) {
	t.Helper()
	if len(h.ml.removed) != 1 || h.ml.removed[0] != want || len(h.ml.members) != 0 {
		t.Fatalf("want one current ID removal %s, got %v, remaining %v", want, h.ml.removed, h.ml.members)
	}
	g := &marklogicv1.MarklogicGroup{}
	err := h.client.Get(t.Context(), client.ObjectKey{Namespace: drainTestNamespace, Name: "dynamic"}, g)
	if deleting {
		if !apierrors.IsNotFound(err) {
			t.Fatalf("group finalizer was not released: %v", err)
		}
	} else if err != nil || g.Status.Dynamic.ReadyReplicas != 0 {
		t.Fatalf("scale-down failed: %v", err)
	}
}
