// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func TestDynamicReplacementExcludesAllObservedPredecessors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		previous  []string
		returning bool
		observed  string
		ready     int32
	}{
		{"initial ID", []string{"2000"}, false, "1000", 0},
		{"intermediate ID", []string{"2000"}, false, "2000", 0},
		{"new ID", []string{"2000"}, false, "3000", 1},
		{"same UID and its own ID", []string{"2000"}, true, "2000", 1},
		{"same UID and stale ID", []string{"2000"}, true, "1000", 0},
		{"several replacements first ID", []string{"b", "a", "c"}, false, "1000", 0},
		{"several replacements middle ID", []string{"b", "a", "c"}, false, "a", 0},
		{"several replacements latest ID", []string{"b", "a", "c"}, false, "c", 0},
		{"several replacements new ID", []string{"b", "a", "c"}, false, "new", 1},
	} {
		for _, visible := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/visibleNotReady=%t", tc.name, visible), func(t *testing.T) {
				h := newDrainHarness(t, 1, 1, false)
				routed := dynamicMembershipRouteForTest(t, h)
				old := legacyJoinedHostForTest(t)
				setDynamicHostRecords(t, h, old)
				h.ml.members = nil
				calls := 0
				h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
				h.ml.joinFn = func(_, _ string) error {
					calls++
					return errors.New("dynamic host init POST /admin/v1/init: EOF")
				}
				pass := func(want int32) {
					t.Helper()
					if err := runRecoveryLifecycleForTest(h); err != nil {
						t.Fatal(err)
					}
					s := h.group().Status.Dynamic
					if s.ReadyReplicas != want || routed() != (want == 1) {
						t.Fatalf("expected ready=%d and matching route, calls=%d removed=%v host=%+v", want, calls, h.ml.removed, s.Hosts[0])
					}
				}
				show := func(id string) { h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, HostID: id, Online: true}} }
				var uid types.UID
				for i, id := range tc.previous {
					uid = types.UID(fmt.Sprintf("previous-%d", i))
					recreateDynamicPodForTest(t, h, uid, true, i == 0)
					pass(0)
					if visible {
						pod := &corev1.Pod{}
						if err := h.client.Get(t.Context(), types.NamespacedName{Name: old.PodName, Namespace: drainTestNamespace}, pod); err != nil {
							t.Fatal(err)
						}
						pod.Status.Conditions = nil
						if err := h.client.Status().Update(t.Context(), pod); err != nil {
							t.Fatal(err)
						}
					} else {
						h.deletePod(old.PodName)
					}
					show(id)
					pass(0)
					pass(0) // repeated observation is not another replacement
					if visible {
						h.deletePod(old.PodName)
					}
					h.ml.members = nil
					pass(0)
				}
				wantCalls := len(tc.previous)
				if !tc.returning {
					uid = "last"
					wantCalls++
				}
				recreateDynamicPodForTest(t, h, uid, true, false)
				if !tc.returning {
					pass(0)
				}
				show(tc.observed)
				pass(tc.ready)
				if calls != wantCalls || dynamicPodMarkedDeleted(t, h, uid) {
					t.Fatalf("unexpected init or Pod recreation: calls=%d want=%d", calls, wantCalls)
				}
				if tc.ready == 0 {
					if len(h.ml.removed) != 1 || h.ml.removed[0] != tc.observed {
						t.Fatalf("wrong stale membership removal %v", h.ml.removed)
					}
					show("new")
				}
				for range 3 {
					pass(1)
				}
				row := h.group().Status.Dynamic.Hosts[0]
				if calls != wantCalls || row.MemberPodUID != string(uid) || row.PendingInit != nil || row.IdentityHistory != nil || row.RemovalAttempts != 0 || len(h.ml.removed) != int(1-tc.ready) {
					t.Fatalf("replacement did not converge: %+v init=%d removed=%v", row, calls, h.ml.removed)
				}
			})
		}
	}

}

func TestDynamicHostIDObservedBeforeInitCannotConfirmLaterDispatch(t *testing.T) {
	for _, immediate := range []bool{false, true} {
		t.Run(fmt.Sprintf("immediate=%t", immediate), func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			routed := dynamicMembershipRouteForTest(t, h)
			row := legacyJoinedHostForTest(t)
			setDynamicHostRecords(t, h, row)
			h.ml.members = nil
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "", errors.New("token unavailable") }
			show := func(id string) { h.ml.members = []mlmanage.GroupHost{{Name: row.Hostname, HostID: id, Online: true}} }
			calls := 0
			h.ml.joinFn = func(_, _ string) error {
				calls++
				if immediate {
					show("before-init")
					return nil
				}
				return errors.New("dynamic host init POST /admin/v1/init: EOF")
			}
			pass := func(ready int32) {
				t.Helper()
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				s := h.group().Status.Dynamic
				if s.ReadyReplicas != ready || routed() != (ready == 1) {
					t.Fatalf("want ready=%d and matching route, init=%d removed=%v host=%+v", ready, calls, h.ml.removed, s.Hosts[0])
				}
			}
			recreateDynamicPodForTest(t, h, "replacement", true, true)
			pass(0)
			h.deletePod(row.PodName)
			show("before-init")
			pass(0)
			h.ml.members = nil
			pass(0)
			if calls != 0 {
				t.Fatal("init sent without a token")
			}
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
			recreateDynamicPodForTest(t, h, "replacement", true, false)
			pass(0)
			for _, id := range []string{"before-init", "1000", "before-init"} {
				show(id)
				pass(0)
			}
			show("actual-new-member")
			pass(1)
			pass(1)
			if calls != 1 || dynamicPodMarkedDeleted(t, h, "replacement") || h.group().Status.Dynamic.Hosts[0].IdentityHistory != nil {
				t.Fatalf("expected one init and convergence without a Pod deletion, got %d init(s)", calls)
			}
		})
	}
}

func TestDynamicIdentityCheckpointRequiresMatchingCRD(t *testing.T) {
	for _, dispatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("dispatch=%t", dispatch), func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			old := legacyJoinedHostForTest(t)
			setDynamicHostRecords(t, h, old)
			if dispatch {
				recreateDynamicPodForTest(t, h, "replacement", true, true)
				h.ml.members = nil
			} else {
				h.deletePod(old.PodName)
				h.ml.members[0].HostID = "other"
			}
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
			h.ml.joinFn = func(_, _ string) error { t.Fatal("init sent before a durable checkpoint"); return nil }
			before := h.group()
			writes := 0
			h.client = interceptor.NewClient(h.client, interceptor.Funcs{
				SubResourcePatch: func(_ context.Context, _ client.Client, sub string, obj client.Object, _ client.Patch, opts ...client.SubResourcePatchOption) error {
					writes++
					options := (&client.SubResourcePatchOptions{}).ApplyOptions(opts)
					host := obj.(*marklogicv1.MarklogicGroup).Status.Dynamic.Hosts[0]
					if sub != "status" || options.FieldValidation != metav1.FieldValidationStrict ||
						host.IdentityHistory == nil || (host.PendingInit != nil) != dispatch {
						t.Fatalf("unsafe checkpoint for a potentially older CRD: %+v", host)
					}
					return apierrors.NewBadRequest("rejected patch containing private-resource-data")
				},
			})
			for range 2 {
				err := runRecoveryLifecycleForTest(h)
				if err == nil || !strings.Contains(err.Error(), "MarklogicGroup CRD") || strings.Contains(err.Error(), "private-resource-data") {
					t.Fatalf("expected a redacted CRD diagnostic, got %v", err)
				}
			}
			if writes != 2 || h.group().ResourceVersion != before.ResourceVersion || len(h.ml.removed) != 0 {
				t.Fatalf("schema rejection mutated resources or retried outside the checkpoint: writes=%d removed=%v", writes, h.ml.removed)
			}
		})
	}
}

func TestDynamicIdentityHistoryRotatesWithoutEvictingEvidence(t *testing.T) {
	row := legacyJoinedHostForTest(t)
	for i := range maxAdditionalHostIDs {
		rememberDynamicHostID(&row, fmt.Sprintf("id-%d", i), "earlier")
	}
	before := row
	oc := &OperatorContext{MarklogicGroup: newDrainHarness(t, 1, 1, false).group()}
	pod := readyDynamicPod(row.PodName)
	pod.CreationTimestamp = metav1.Now()
	build := func(id string) {
		t.Helper()
		hosts, _, ready, joins := oc.buildDynamicHostStatuses([]corev1.Pod{*pod},
			[]mlmanage.GroupHost{{Name: row.Hostname, HostID: id, Online: true}}, []marklogicv1.DynamicHostStatus{row})
		row = hosts[0]
		if row.HostID != id || ready != 0 || len(joins) != 0 || routableDynamicMember(row) ||
			identityHistoryFull(row) || len(row.IdentityHistory.Observed) != maxAdditionalHostIDs {
			t.Fatalf("existing ID counted twice or admitted: %+v", row)
		}
		if _, duplicate := row.IdentityHistory.Observed[id]; duplicate {
			t.Fatalf("active ID %s was also counted in history", id)
		}
	}
	build("id-1")
	build("id-2")
	build("1000")
	if before.IdentityHistory.Observed["id-1"] != "earlier" || before.IdentityHistory.Observed["id-2"] != "earlier" {
		t.Fatal("building the next status mutated the input history")
	}
	for _, pair := range [][2]string{{strings.Repeat("x", 129), ""}, {"other", strings.Repeat("y", 129)}} {
		oversize := marklogicv1.DynamicHostStatus{}
		rememberDynamicHostID(&oversize, pair[0], pair[1])
		if !identityHistoryFull(oversize) || len(oversize.IdentityHistory.Observed) != 0 {
			t.Fatal("unbounded supplemental host ID or UID")
		}
	}
}

func TestDynamicIdentityHistoryBoundsAndReentry(t *testing.T) {
	h := newDrainHarness(t, 1, 1, false)
	routed := dynamicMembershipRouteForTest(t, h)
	old := legacyJoinedHostForTest(t)
	setDynamicHostRecords(t, h, old)
	h.deletePod(old.PodName)
	h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { t.Fatal("unexpected token request"); return "", nil }
	pass := func(id string) marklogicv1.DynamicHostStatus {
		t.Helper()
		h.ml.members = nil
		if id != "" {
			h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, HostID: id, Online: true}}
		}
		if err := runRecoveryLifecycleForTest(h); err != nil {
			t.Fatal(err)
		}
		s := h.group().Status.Dynamic
		if s.ReadyReplicas != 0 || routed() || len(h.ml.removed) != 0 || len(s.Hosts) != 1 {
			t.Fatalf("unexpected membership or traffic while tracking old IDs: %+v removed=%v", s, h.ml.removed)
		}
		return s.Hosts[0]
	}
	for i := range maxAdditionalHostIDs {
		id := fmt.Sprintf("previous-%d", i)
		pass(id)
		row := pass(id)
		if identityHistoryFull(row) || len(row.IdentityHistory.Observed) != i+1 || !old.LastUpdated.Equal(row.LastUpdated) {
			t.Fatalf("duplicate or timestamp drift at %d: %+v", i, row)
		}
	}
	row := pass("first-not-recordable")
	if !identityHistoryFull(row) {
		t.Fatal("additional distinct IDs must block automatic recovery, never displace old evidence")
	}
	recreateDynamicPodForTest(t, h, "after-overflow", true, false)
	for _, id := range []string{"", "previous-0", "1000", "previous-15", "first-not-recordable", "new", ""} {
		row = pass(id)
		status := h.group().Status.Dynamic
		if status.Phase != dynamicPhaseDegraded || status.Reason != dynamicReasonIdentityHistoryFull ||
			!identityHistoryFull(row) || len(row.IdentityHistory.Observed) != maxAdditionalHostIDs ||
			row.HostID != old.HostID || dynamicPodMarkedDeleted(t, h, "after-overflow") {
			t.Fatalf("unsafe overflow handling: %+v", status)
		}
		for i := range maxAdditionalHostIDs {
			if _, found := row.IdentityHistory.Observed[fmt.Sprintf("previous-%d", i)]; !found {
				t.Fatalf("silently evicted prior ID %d", i)
			}
		}
	}
	h.setDesired(0)
	h.deletePod(old.PodName)
	oc := &OperatorContext{MarklogicGroup: h.group()}
	if hosts, _, _, _ := oc.buildDynamicHostStatuses(nil, nil, []marklogicv1.DynamicHostStatus{row}); len(hosts) != 0 {
		t.Fatal("out-of-scope ordinal retained history after both Pod and member disappeared")
	}
}

func TestDynamicHistoryBoundDoesNotFreezeOtherOrdinals(t *testing.T) {
	h := newDrainHarness(t, 2, 2, false)
	blocked := legacyJoinedHostForTest(t)
	blocked.IdentityHistory = &marklogicv1.DynamicHostIdentityHistory{Exhausted: true}
	setDynamicHostRecords(t, h, blocked)
	h.ml.members = nil
	h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
	calls := 0
	h.ml.joinFn = func(name, _ string) error {
		if name != drainPodFQDN("dynamic-1") {
			t.Fatalf("dispatched to quarantined host %s", name)
		}
		calls++
		h.ml.members = []mlmanage.GroupHost{{Name: name, HostID: "other", Online: true}}
		return nil
	}
	for range 3 {
		oc := &OperatorContext{Ctx: t.Context(), Client: h.client, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
		step := oc.reconcileDynamicLifecycle(h.ml, "ml", "dynamic", "PT15M", 2)
		if step.Completed() {
			if _, err := step.Output(); err != nil {
				t.Fatal(err)
			}
		}
	}
	s := h.group().Status.Dynamic
	first, _ := findDynamicHostStatusByPod(s.Hosts, "dynamic-0")
	second, _ := findDynamicHostStatusByPod(s.Hosts, "dynamic-1")
	if calls != 1 || s.ReadyReplicas != 1 || s.Reason != dynamicReasonIdentityHistoryFull ||
		routableDynamicMember(first) || !routableDynamicMember(second) || len(h.ml.removed) != 0 {
		t.Fatalf("unrelated ordinal did not converge independently: init=%d status=%+v", calls, s)
	}
}

func TestDynamicIdentityReturningBeforeReadiness(t *testing.T) {
	for _, tc := range []struct {
		name     string
		notReady []string
		ready    string
		stale    bool
	}{
		{"old", []string{"2000", "1000"}, "1000", true},
		{"old repeated", []string{"2000", "1000", "1000"}, "1000", true},
		{"old after gap", []string{"2000", "1000", ""}, "1000", true},
		{"old returns twice", []string{"2000", "1000", "2000", "1000"}, "1000", true},
		{"own after old", []string{"2000", "1000"}, "2000", false},
		{"own before ready", []string{"2000", "1000", "2000"}, "2000", false},
		{"own after gap", []string{"2000", "1000", ""}, "2000", false},
		{"own only", []string{"2000"}, "2000", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDrainHarness(t, 1, 1, false)
			routed := dynamicMembershipRouteForTest(t, h)
			old := legacyJoinedHostForTest(t)
			setDynamicHostRecords(t, h, old)
			recreateDynamicPodForTest(t, h, "replacement", true, true)
			calls := 0
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
			h.ml.joinFn = func(_, _ string) error { calls++; return errors.New("dynamic host init POST /admin/v1/init: EOF") }
			pass := func(id string, want int32) {
				t.Helper()
				h.ml.members = nil
				if id != "" {
					h.ml.members = []mlmanage.GroupHost{{Name: old.Hostname, HostID: id, Online: true}}
				}
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				s := h.group().Status.Dynamic
				row := s.Hosts[0]
				if row.HostID == old.HostID && row.MemberPodUID == "replacement" {
					t.Errorf("old host ID assigned to new UID during %q: %+v", id, row)
				}
				if s.ReadyReplicas != want || routed() != (want == 1) || calls != 1 || dynamicPodMarkedDeleted(t, h, "replacement") {
					t.Fatalf("listed=%q expected ready=%d, ready=%d route=%t init=%d removed=%v row=%+v", id, want, s.ReadyReplicas, routed(), calls, h.ml.removed, row)
				}
			}
			pass("", 0)
			pod := makeDynamicPodReadyForTest(t, h)
			pod.Status.Conditions = nil
			if err := h.client.Status().Update(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			for _, id := range tc.notReady {
				pass(id, 0)
			}
			if len(h.ml.removed) != 0 {
				t.Fatal("removed membership before local readiness")
			}
			makeDynamicPodReadyForTest(t, h)
			if tc.stale {
				pass(tc.ready, 0)
				if !reflect.DeepEqual(h.ml.removed, []string{"1000"}) {
					t.Fatalf("removed=%v", h.ml.removed)
				}
			} else if len(h.ml.removed) != 0 {
				t.Fatal("unexpected member removal")
			}
			pass("2000", 1)
			pass("2000", 1)
			row := h.group().Status.Dynamic.Hosts[0]
			if row.HostID != "2000" || row.MemberPodUID != "replacement" || row.IdentityHistory != nil || row.RemovalAttempts != 0 {
				t.Fatalf("did not settle on the current Pod: %+v", row)
			}
		})
	}
}

func TestDynamicIdentityOverflowPreservesPrimary(t *testing.T) {
	for _, ready := range []bool{false, true} {
		for _, known := range []bool{false, true} {
			t.Run(fmt.Sprintf("ready=%t/known=%t", ready, known), func(t *testing.T) {
				h := newDrainHarness(t, 1, 1, false)
				routed := dynamicMembershipRouteForTest(t, h)
				old := legacyJoinedHostForTest(t)
				old.PodUID, old.MemberPodUID = "old", "old"
				for i := range maxAdditionalHostIDs {
					rememberDynamicHostID(&old, fmt.Sprintf("recorded-%d", i), "older")
				}
				setDynamicHostRecords(t, h, old)
				recreateDynamicPodForTest(t, h, "replacement", ready, true)
				id := "overflow"
				if known {
					id = "recorded-2"
				}
				h.ml.members[0].HostID = id
				if err := runRecoveryLifecycleForTest(h); err != nil {
					t.Fatal(err)
				}
				row := h.group().Status.Dynamic.Hosts[0]
				if routed() || h.group().Status.Dynamic.ReadyReplicas != 0 {
					t.Fatal("unconfirmed ID admitted")
				}
				if known {
					if identityHistoryFull(row) || row.HostID != id || len(row.IdentityHistory.Observed) != maxAdditionalHostIDs || row.IdentityHistory.Observed[old.HostID] != "old" {
						t.Fatalf("returning ID did not rotate safely: %+v", row)
					}
					if ready != (len(h.ml.removed) == 1) || (ready && h.ml.removed[0] != id) {
						t.Fatalf("wrong removal %v", h.ml.removed)
					}
					return
				}
				for range 2 {
					if !identityHistoryFull(row) || row.HostID != old.HostID || !reflect.DeepEqual(row.IdentityHistory.Observed, old.IdentityHistory.Observed) ||
						len(h.ml.removed) != 0 || dynamicPodMarkedDeleted(t, h, "replacement") {
						t.Fatalf("overflow displaced evidence or caused side effects: primary=%q removed=%v", row.HostID, h.ml.removed)
					}
					if err := runRecoveryLifecycleForTest(h); err != nil {
						t.Fatal(err)
					}
					row = h.group().Status.Dynamic.Hosts[0]
				}
			})
		}
	}
}

func TestDynamicIdentityOverflowRetainsSiblingTimer(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%t", restart), func(t *testing.T) {
			h := newDrainHarness(t, 2, 2, false)
			blocked := legacyJoinedHostForTest(t)
			blocked.IdentityHistory = &marklogicv1.DynamicHostIdentityHistory{Exhausted: true}
			records := []marklogicv1.DynamicHostStatus{blocked}
			if restart {
				records = append(records, marklogicv1.DynamicHostStatus{PodName: "dynamic-1", Hostname: drainPodFQDN("dynamic-1"), State: dynamicHostStateJoined, HostID: "1001", PodUID: "dynamic-1-uid", MemberPodUID: "dynamic-1-uid"})
			}
			setDynamicHostRecords(t, h, records...)
			h.ml.members = nil
			calls := 0
			h.ml.requestTokenFn = func(_, _, _, _ string) (string, error) { return "token", nil }
			h.ml.joinFn = func(name, _ string) error {
				if name != drainPodFQDN("dynamic-1") {
					t.Fatalf("wrong target %s", name)
				}
				calls++
				return errors.New("dynamic host init POST /admin/v1/init: EOF")
			}
			pass := func() time.Duration {
				t.Helper()
				oc := &OperatorContext{Ctx: t.Context(), Client: h.client, MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
				step := oc.reconcileDynamicLifecycle(h.ml, "ml", "dynamic", "PT15M", 2)
				if !step.Completed() {
					return 0
				}
				r, err := step.Output()
				if err != nil {
					t.Fatal(err)
				}
				return r.RequeueAfter
			}
			if wait := pass(); wait <= 0 {
				t.Fatal("init did not schedule an initial recheck")
			}
			for range 2 {
				wait := pass()
				s := h.group().Status.Dynamic
				row, _ := findDynamicHostStatusByPod(s.Hosts, "dynamic-1")
				if wait <= 0 || row.PendingInit == nil || wait > time.Until(row.PendingInit.RecheckAfter.Time)+time.Second ||
					calls != 1 || len(h.ml.removed) != 0 || s.ReadyReplicas != 0 || routableDynamicMember(row) {
					t.Fatalf("lost sibling recheck: wait=%s init=%d pending=%t reason=%s", wait, calls, row.PendingInit != nil, s.Reason)
				}
			}
			h.ml.members = []mlmanage.GroupHost{{Name: drainPodFQDN("dynamic-1"), HostID: "1001", Online: true}}
			pass()
			s := h.group().Status.Dynamic
			row, _ := findDynamicHostStatusByPod(s.Hosts, "dynamic-1")
			if s.ReadyReplicas != 1 || !routableDynamicMember(row) || row.PendingInit != nil || calls != 1 || len(h.ml.removed) != 0 {
				t.Fatalf("sibling failed to settle: %+v", s)
			}
		})
	}
}
