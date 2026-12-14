// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"errors"
	"fmt"
	"testing"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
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

func reconcileMemberCleanupForTest(t *testing.T, h *drainHarness) {
	t.Helper()
	g := h.group()
	oc := &OperatorContext{Ctx: t.Context(), Client: h.client, MarklogicGroup: g, Recorder: h.recorder, ReqLogger: log.Log}
	oc.WorkloadClientFactory = func(mlmanage.ClientOptions) mlmanage.WorkloadClient { return h.ml }
	oc.HostRetirementClientFactory = func(mlmanage.ClientOptions) mlmanage.HostRetirementClient { return h.ml }
	step := oc.reconcileDynamicLifecycle(cleanupMembershipClient{h.ml}, "ml", "dynamic", "PT15M", desiredDynamicReplicas(g))
	if step.Completed() {
		if _, err := step.Output(); err != nil {
			t.Fatal(err)
		}
	}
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
