// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Exercise the group handler, including the StatefulSet reconcile before
// dynamic lifecycle and its ordinary in-scope Pod finalizer cleanup.
func reversalHarness(t *testing.T, pvc bool) (*drainHarness, func(), func(int32)) {
	t.Helper()
	cluster := drainCluster(false)
	cluster.Spec.MarkLogicGroups[0].Replicas = ptr.To(int32(1))
	h := newDrainHarness(t, 2, 1, pvc, cluster,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: drainTestNamespace}})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	group := h.group()
	group.Spec.Image = "marklogic:12.0"
	group.Spec.GroupConfig = &marklogicv1.GroupConfig{Name: "dynamic"}
	group.Spec.HugePages = &marklogicv1.HugePages{}
	group.Spec.LogCollection = &marklogicv1.LogCollection{}
	group.Spec.Service.Type = corev1.ServiceTypeClusterIP
	group.OwnerReferences = []metav1.OwnerReference{marklogicClusterAsOwner(cluster)}
	controllerutil.AddFinalizer(group, dynamicGroupCleanupFinalizer)
	must(h.client.Update(t.Context(), group))
	sts := &appsv1.StatefulSet{}
	must(h.client.Get(t.Context(), client.ObjectKeyFromObject(group), sts))
	spec := generateStatefulSetsDef(sts.ObjectMeta, generateStatefulSetsParams(group), marklogicServerAsOwner(group), generateContainerParams(group)).Spec
	spec.Replicas = sts.Spec.Replicas
	sts.Spec = spec
	must(h.client.Update(t.Context(), sts))
	h.ml.listHostsFn = func() ([]mlmanage.HostStatus, error) {
		return []mlmanage.HostStatus{{Name: group.Spec.BootstrapHost, Online: true, Version: "12.0-1"}}, nil
	}
	factory := NewDynamicManagementClient
	NewDynamicManagementClient = func(mlmanage.ClientOptions) mlmanage.Client { return h.ml }
	t.Cleanup(func() { NewDynamicManagementClient = factory })
	step := func() {
		t.Helper()
		oc := &OperatorContext{Ctx: t.Context(), Client: h.client, Scheme: h.client.Scheme(),
			MarklogicGroup: h.group(), Recorder: h.recorder, ReqLogger: log.Log}
		oc.WorkloadClientFactory = func(mlmanage.ClientOptions) mlmanage.WorkloadClient { return h.ml }
		oc.HostRetirementClientFactory = func(mlmanage.ClientOptions) mlmanage.HostRetirementClient { return h.ml }
		_, err := oc.ReconsileMarklogicGroupHandler()
		must(err)
	}
	for i := 0; i < 8 && h.drain() == nil; i++ {
		step()
	}
	if d := h.drain(); d == nil || d.Target.PodUID != "dynamic-1-uid" || d.Target.HostID != "1001" {
		t.Fatalf("no bound target: %+v", h.group().Status.Dynamic)
	}
	raise := func(n int32) {
		t.Helper()
		must(h.client.Get(t.Context(), client.ObjectKeyFromObject(cluster), cluster))
		cluster.Spec.MarkLogicGroups[0].Replicas = &n
		must(h.client.Update(t.Context(), cluster))
		h.setDesired(n)
	}
	return h, step, raise
}

func TestDynamicDrainReversalDuringTermination(t *testing.T) {
	for _, pvc := range []bool{false, true} {
		for _, desired := range []int32{2, 3} {
			for _, stage := range []string{"before observation", "recorded", "timeout", "cancelling", "restoring", "authorized"} {
				t.Run(fmt.Sprintf("pvc=%t/desired=%d/%s", pvc, desired, stage), func(t *testing.T) {
					h, step, raise := reversalHarness(t, pvc)
					target := h.drain().Target
					switch stage {
					case "timeout":
						h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
							expired := metav1.NewTime(time.Now().Add(-time.Minute))
							d.Deadline = &expired
						})
						step()
						if h.drain().Reason != drainReasonTimedOut {
							t.Fatalf("expected a latched timeout: %+v", h.drain())
						}
					case "cancelling", "restoring":
						raise(desired)
						step()
						if stage == "restoring" {
							step()
						}
						if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseCancelling || d.TrafficRestoreAuthorized != (stage == "restoring") {
							t.Fatalf("did not reach cancellation: %+v", d)
						}
					case "authorized":
						for i := 0; i < 9 && h.drain().Phase != marklogicv1.DynamicDrainPhaseDeletingPod; i++ {
							step()
						}
						if d := h.drain(); d.Checkpoint == nil || d.Checkpoint.AuthorizedAt == nil || h.replicas() != 2 {
							t.Fatalf("wrong authorization checkpoint: %+v", d)
						}
					}
					key := client.ObjectKey{Namespace: drainTestNamespace, Name: target.PodName}
					pod := &corev1.Pod{}
					if err := h.client.Get(t.Context(), key, pod); err != nil {
						t.Fatal(err)
					}
					if err := h.client.Delete(t.Context(), pod); err != nil {
						t.Fatal(err)
					}
					if stage == "recorded" {
						step()
						if d := h.drain(); !d.UnplannedTermination || d.Checkpoint == nil || d.Checkpoint.RemovalRequested || d.Checkpoint.AuthorizedAt != nil {
							t.Fatalf("wrong reversal point: %+v", d)
						}
					}
					if stage != "cancelling" && stage != "restoring" {
						raise(desired)
					}
					step()
					if err := h.client.Get(t.Context(), key, pod); err != nil || !controllerutil.ContainsFinalizer(pod, dynamicHostCleanupFinalizer) ||
						h.replicas() != 2 || h.drain().Target != target || !h.drain().UnplannedTermination || h.drain().TrafficRestoreAuthorized {
						t.Fatalf("target lost before cleanup: replicas=%d podError=%v phase=%s reason=%s", h.replicas(), err, h.drain().Phase, h.drain().Reason)
					}
					for i := 0; i < 10 && h.drain().Phase != marklogicv1.DynamicDrainPhaseCompleted; i++ {
						step()
					}
					d := h.drain()
					if err := h.client.Get(t.Context(), key, pod); !apierrors.IsNotFound(err) || d.Phase != marklogicv1.DynamicDrainPhaseCompleted ||
						!d.UnplannedTermination || d.Target != target || h.replicas() != 1 || drainReadyCondition(d).Status != metav1.ConditionFalse ||
						pvc && len(h.ml.removed) != 0 || !pvc && (len(h.ml.removed) != 1 || h.ml.removed[0] != "1001") {
						t.Fatalf("retirement did not finish: phase=%s replicas=%d removed=%v podError=%v", d.Phase, h.replicas(), h.ml.removed, err)
					}
					step()
					if h.replicas() != desired {
						t.Fatalf("capacity not restored: got %d want %d", h.replicas(), desired)
					}
				})
			}
		}
	}
}

func TestDynamicDrainReversalStillCancelsHealthyTarget(t *testing.T) {
	for _, pvc := range []bool{false, true} {
		for _, desired := range []int32{2, 3} {
			t.Run(fmt.Sprintf("pvc=%t/desired=%d", pvc, desired), func(t *testing.T) {
				h, step, raise := reversalHarness(t, pvc)
				h.ml.requests = 1
				for i := 0; i < 5 && h.drain().Phase != marklogicv1.DynamicDrainPhaseWaitingForWork; i++ {
					step()
				}
				if h.drain().Phase != marklogicv1.DynamicDrainPhaseWaitingForWork {
					t.Fatalf("expected work in progress, got %+v", h.drain())
				}
				raise(desired)
				for i := 0; i < 6 && h.drain().Phase != marklogicv1.DynamicDrainPhaseCancelled; i++ {
					step()
				}
				d := h.drain()
				if d.Phase != marklogicv1.DynamicDrainPhaseCancelled || d.UnplannedTermination || len(h.ml.removed) != 0 {
					t.Fatalf("healthy target did not cancel safely: %+v", d)
				}
				step()
				if h.replicas() != desired {
					t.Fatalf("scale-up did not resume after cancellation: got %d want %d", h.replicas(), desired)
				}
			})
		}
	}
}

func TestDynamicDrainReversalFinalizerScope(t *testing.T) {
	for _, mode := range []string{"non-target", "no drain", "completed", "cancelled", "UID changed", "group deletion"} {
		t.Run(mode, func(t *testing.T) {
			h, step, raise := reversalHarness(t, false)
			key := client.ObjectKey{Namespace: drainTestNamespace, Name: "dynamic-1"}
			if mode == "non-target" {
				key.Name = "dynamic-0"
			} else {
				raise(2)
			}
			g := h.group()
			switch mode {
			case "no drain":
				g.Status.Dynamic.Drain = nil
			case "completed":
				g.Status.Dynamic.Drain.Phase = marklogicv1.DynamicDrainPhaseCompleted
			case "cancelled":
				g.Status.Dynamic.Drain.Phase = marklogicv1.DynamicDrainPhaseCancelled
			case "UID changed":
				g.Status.Dynamic.Drain.Target.PodUID = "different"
			}
			if err := h.client.Status().Update(t.Context(), g); err != nil {
				t.Fatal(err)
			}
			pod := &corev1.Pod{}
			if err := h.client.Get(t.Context(), key, pod); err != nil {
				t.Fatal(err)
			}
			if err := h.client.Delete(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			if mode == "group deletion" {
				if err := h.client.Delete(t.Context(), g); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					step()
				}
				if err := h.client.Get(t.Context(), client.ObjectKeyFromObject(g), g); !apierrors.IsNotFound(err) || len(h.ml.members) != 0 {
					t.Fatalf("group teardown blocked: err=%v members=%v", err, h.ml.members)
				}
				return
			}
			step()
			err := h.client.Get(t.Context(), key, pod)
			if mode == "UID changed" {
				if err != nil || !controllerutil.ContainsFinalizer(pod, dynamicHostCleanupFinalizer) || h.drain().Reason != drainReasonIdentityChanged ||
					h.replicas() != 2 || len(h.ml.removed) != 0 {
					t.Fatalf("replacement identity not protected: podError=%v drain=%+v", err, h.drain())
				}
			} else if !apierrors.IsNotFound(err) || len(h.ml.removed) != 0 {
				t.Fatalf("ordinary deletion blocked: podError=%v removed=%v", err, h.ml.removed)
			}
		})
	}
}

func TestDynamicDrainReversalWaitsForOtherFinalizers(t *testing.T) {
	for _, pvc := range []bool{false, true} {
		t.Run(fmt.Sprintf("pvc=%t", pvc), func(t *testing.T) {
			h, step, raise := reversalHarness(t, pvc)
			key := client.ObjectKey{Namespace: drainTestNamespace, Name: h.drain().Target.PodName}
			pod := &corev1.Pod{}
			if err := h.client.Get(t.Context(), key, pod); err != nil {
				t.Fatal(err)
			}
			const other = "test.example.com/hold"
			controllerutil.AddFinalizer(pod, other)
			if err := h.client.Update(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			if err := h.client.Delete(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			step()
			raise(3)
			for range 9 {
				step()
			}
			if err := h.client.Get(t.Context(), key, pod); err != nil || !controllerutil.ContainsFinalizer(pod, other) ||
				controllerutil.ContainsFinalizer(pod, dynamicHostCleanupFinalizer) || h.replicas() != 1 ||
				h.drain().Phase != marklogicv1.DynamicDrainPhaseDeletingPod {
				t.Fatalf("must wait for actual disappearance: error=%v finalizers=%v replicas=%d phase=%s", err, pod.Finalizers, h.replicas(), h.drain().Phase)
			}
			controllerutil.RemoveFinalizer(pod, other)
			if err := h.client.Update(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			step()
			if h.drain().Phase != marklogicv1.DynamicDrainPhaseCompleted || h.replicas() != 1 {
				t.Fatalf("retirement did not complete before growth: %+v", h.drain())
			}
			step()
			if h.replicas() != 3 || pvc && len(h.ml.removed) != 0 || !pvc && len(h.ml.removed) != 1 {
				t.Fatalf("capacity or retirement replay mismatch: replicas=%d removed=%v", h.replicas(), h.ml.removed)
			}
		})
	}
}

// Retire a PVC host, grow the StatefulSet, and request another reduction
// before the StatefulSet controller has recreated the retained ordinal.
func retainedReversalHarness(t *testing.T) (*drainHarness, func(), func(int32), *corev1.Pod) {
	t.Helper()
	h, step, resize := reversalHarness(t, true)
	key := client.ObjectKey{Namespace: drainTestNamespace, Name: "dynamic-1"}
	pod := &corev1.Pod{}
	if err := h.client.Get(t.Context(), key, pod); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10 && h.replicas() != 1; i++ {
		step()
	}
	if h.replicas() != 1 || h.drain().Checkpoint.MembershipAction != membershipActionRetain {
		t.Fatalf("PVC reduction was not authorized: %+v", h.drain())
	}
	if err := h.client.Delete(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
	step()
	step()
	if h.drain().Phase != marklogicv1.DynamicDrainPhaseCompleted || len(h.ml.members) != 2 {
		t.Fatalf("retained membership missing: %+v", h.drain())
	}
	resize(2)
	step()
	if h.replicas() != 2 {
		t.Fatal("expected scale-up before Pod creation")
	}
	resize(1)
	step()
	if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhasePending || d.Target.PodUID != "" || d.Target.HostID != "1001" {
		t.Fatalf("expected a pending retained target without a Pod: %+v", d)
	}
	restored := readyDynamicPod(key.Name)
	restored.UID = "restored-1"
	restored.OwnerReferences = pod.OwnerReferences
	return h, step, resize, restored
}

func TestDynamicDrainReversalBeforePodCreation(t *testing.T) {
	for _, desired := range []int32{2, 3} {
		for _, mode := range []string{"normal", "late", "retry", "conflict", "terminate", "terminate after retry"} {
			t.Run(fmt.Sprintf("desired=%d/%s", desired, mode), func(t *testing.T) {
				h, step, resize, pod := retainedReversalHarness(t)
				retry := mode == "retry" || mode == "terminate after retry"
				terminate := mode == "terminate" || mode == "terminate after retry"
				resize(desired)
				if mode == "late" || retry {
					step()
				}
				if retry {
					step()
					d := h.drain()
					if d.Reason != drainReasonCancellationFailed || d.Target.PodUID != "" {
						t.Fatalf("absent Pod must not be authorized: %+v", d)
					}
					requestReversalRetry(t, h)
				}
				if err := h.client.Create(t.Context(), pod); err != nil {
					t.Fatal(err)
				}
				if mode == "conflict" {
					h.failNext = func(obj client.Object) error {
						if g, ok := obj.(*marklogicv1.MarklogicGroup); ok && dynamicDrainRecord(g).Target.PodUID != "" {
							h.failNext = nil
							return apierrors.NewConflict(marklogicv1.GroupVersion.WithResource("marklogicgroups").GroupResource(), g.Name, errors.New("stale binding"))
						}
						return nil
					}
					step()
					if h.failNext != nil || h.drain().Target.PodUID != "" || reversalTargetRouted(t, h) {
						t.Fatal("failed binding update must not restore traffic")
					}
				}
				step()
				if d := h.drain(); d.Target.PodUID != string(pod.UID) || d.TrafficRestoreAuthorized || h.replicas() != 2 || reversalTargetRouted(t, h) || retry && d.Attempt != 2 {
					t.Fatalf("first binding must be persisted before routing or growth: %+v", d)
				}
				if terminate {
					if err := h.client.Delete(t.Context(), pod); err != nil {
						t.Fatal(err)
					}
				}
				for range 8 {
					if dynamicDrainTerminal(h.drain().Phase) {
						break
					}
					step()
				}
				d := h.drain()
				t.Logf("phase=%s reason=%s uid=%q host=%q attempt=%d replicas=%d", d.Phase, d.Reason, d.Target.PodUID, d.Target.HostID, d.Attempt, h.replicas())
				if d.Target.PodUID != string(pod.UID) || d.Target.HostID != "1001" || len(h.ml.removed) != 0 || len(h.ml.members) != 2 {
					t.Fatal("retained member was not bound to its returning Pod")
				}
				if terminate {
					if d.Phase != marklogicv1.DynamicDrainPhaseCompleted || !d.UnplannedTermination || h.replicas() != 1 ||
						!apierrors.IsNotFound(h.client.Get(t.Context(), client.ObjectKeyFromObject(pod), pod)) {
						t.Fatalf("termination did not finish: %+v", d)
					}
				} else if d.Phase != marklogicv1.DynamicDrainPhaseCancelled || !d.TrafficRestoreAuthorized || !reversalTargetRouted(t, h) {
					t.Fatalf("failed to cancel or consume retry: %+v", d)
				}
				step()
				if h.replicas() != desired {
					t.Fatalf("replicas=%d, want %d", h.replicas(), desired)
				}
			})
		}
	}
}

func reversalTargetRouted(t *testing.T, h *drainHarness) bool {
	t.Helper()
	cluster := drainCluster(true)
	cluster.Spec.ClusterDomain = "cluster.local"
	cluster.Spec.Image = "marklogic:12.0"
	cluster.Spec.HAProxy = &marklogicv1.HAProxy{Enabled: true, ReplicaCount: 1, FrontendPort: 80, AppServers: []marklogicv1.AppServers{{Name: "app", Port: 8000, Path: "/console"}}}
	cluster.Spec.MarkLogicGroups[0].Replicas = h.group().Spec.Replicas
	cluster.Spec.MarkLogicGroups[0].HAProxy = &marklogicv1.HAProxyGroup{Enabled: true}
	cfg, _, err := generateDynamicDrainHAProxyData(t.Context(), h.client, cluster)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(cfg["haproxy.cfg"], drainPodFQDN("dynamic-1")+":8000")
}

func TestDynamicDrainReversalRejectsUnverifiedTarget(t *testing.T) {
	for _, mode := range []string{"terminating", "unready", "offline", "wrong owner", "other group", "other parent", "other StatefulSet",
		"storage change", "missing host", "different host", "same short name", "duplicate", "ambiguous without ID", "different UID after binding"} {
		t.Run(mode, func(t *testing.T) {
			h, step, resize, pod := retainedReversalHarness(t)
			resize(2)
			switch mode {
			case "unready":
				pod.Status.Phase = corev1.PodPending
			case "offline":
				h.ml.online = false
			case "wrong owner":
				pod.OwnerReferences[0].UID = "other"
			case "missing host":
				h.ml.members = h.ml.members[:1]
			case "different host":
				h.ml.members[1].HostID = "2001"
			case "same short name":
				h.ml.members[1].Name = "dynamic-1.dynamic.other.svc.cluster.local"
			case "duplicate":
				h.ml.members = append(h.ml.members, h.ml.members[1])
			case "ambiguous without ID":
				h.ml.members[1].Name = "dynamic-1"
				h.ml.members = append(h.ml.members, h.ml.members[1])
				h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) { d.Target.HostID = "" })
			case "other group":
				h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) { d.Target.GroupUID = "other" })
			case "other parent":
				h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) { d.Target.ClusterName = "other" })
			case "other StatefulSet":
				h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) { d.Target.StatefulSetUID = "other" })
			case "storage change":
				h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) { d.Target.PVCBacked = false })
			case "different UID after binding":
				if err := h.client.Create(t.Context(), pod.DeepCopy()); err != nil {
					t.Fatal(err)
				}
				step()
				if h.drain().Target.PodUID != string(pod.UID) {
					t.Fatal("expected a persisted binding")
				}
				h.deletePod(pod.Name)
				pod.UID = "different"
			}
			target := h.drain().Target
			if err := h.client.Create(t.Context(), pod); err != nil {
				t.Fatal(err)
			}
			if mode == "terminating" {
				if err := h.client.Delete(t.Context(), pod); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				step()
			}
			requestReversalRetry(t, h)
			for range 3 {
				step()
			}
			d := h.drain()
			if d.Phase != marklogicv1.DynamicDrainPhaseBlocked || d.Target != target || d.TrafficRestoreAuthorized ||
				d.UnplannedTermination || h.replicas() != 2 || len(h.ml.removed) != 0 || reversalTargetRouted(t, h) {
				t.Fatalf("unverified identity was accepted: %+v", d)
			}
			if err := h.client.Get(t.Context(), client.ObjectKeyFromObject(pod), pod); err != nil || !controllerutil.ContainsFinalizer(pod, dynamicHostCleanupFinalizer) {
				t.Fatalf("unverified Pod lost protection: %v", err)
			}
		})
	}
}

func TestDynamicDrainReversalAfterPVCAuthorization(t *testing.T) {
	// A request that stays at 1 and either reversal must honor the same
	// authorization and fresh safety checks.
	for _, desired := range []int32{1, 2, 3} {
		for _, mode := range []string{"healthy", "new work", "UID changed", "host changed", "expired", "interrupted cancellation",
			"invalid reduction", "duplicate host", "blocked cancellation"} {
			t.Run(fmt.Sprintf("desired=%d/%s", desired, mode), func(t *testing.T) {
				h, step, resize := reversalHarness(t, true)
				for i := 0; i < 9 && h.drain().Phase != marklogicv1.DynamicDrainPhaseDeletingPod; i++ {
					step()
				}
				original := h.drain()
				cp := original.Checkpoint
				if cp == nil || cp.AuthorizedAt == nil || cp.ReplicasFrom != 2 || cp.ReplicasTo != 1 || cp.RemovalRequested ||
					cp.MembershipAction != membershipActionRetain || h.replicas() != 2 {
					t.Fatalf("missing PVC authorization: %+v", original)
				}
				switch mode {
				case "UID changed":
					h.deletePod(original.Target.PodName)
					replacement := readyDynamicPod(original.Target.PodName)
					replacement.UID = "other"
					if err := h.client.Create(t.Context(), replacement); err != nil {
						t.Fatal(err)
					}
				case "host changed":
					h.ml.members[1].HostID = "other"
				case "new work":
					h.ml.requests = 1
				case "expired":
					h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
						d.Deadline = &metav1.Time{Time: time.Now().Add(-time.Minute)}
					})
				case "invalid reduction":
					h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) { d.Checkpoint.ReplicasTo = 0 })
				case "duplicate host":
					h.ml.members = append(h.ml.members, h.ml.members[1])
				case "blocked cancellation":
					h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
						d.Phase, d.ResumePhase = marklogicv1.DynamicDrainPhaseBlocked, marklogicv1.DynamicDrainPhaseCancelling
						d.Reason = drainReasonIdentityChanged
					})
				case "interrupted cancellation":
					// A prior controller persisted cancellation despite the authorization.
					h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) {
						d.Phase = marklogicv1.DynamicDrainPhaseCancelling
						d.TrafficRestoreAuthorized = true
					})
				}
				if mode == "UID changed" || mode == "host changed" {
					step()
					resize(desired)
				} else {
					resize(desired)
					step()
				}
				d := h.drain()
				t.Logf("first phase=%s reason=%s replicas=%d", d.Phase, d.Reason, h.replicas())
				if mode == "invalid reduction" || mode == "duplicate host" || mode == "blocked cancellation" {
					step()
					if d = h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseBlocked || d.Target != original.Target ||
						d.TrafficRestoreAuthorized || h.replicas() != 2 || len(h.ml.removed) != 0 {
						t.Fatalf("invalid or blocked reduction applied: replicas=%d phase=%s", h.replicas(), d.Phase)
					}
					return
				}
				if mode == "new work" {
					if d.Phase != marklogicv1.DynamicDrainPhaseWaitingForWork || d.Checkpoint == nil || d.Checkpoint.AuthorizedAt != nil ||
						d.Checkpoint.DrainVerifiedAt != nil || d.Checkpoint.ReplicasFrom != 2 || d.Checkpoint.ReplicasTo != 1 || h.replicas() != 2 {
						t.Fatalf("fresh work must revoke permission to reduce: %+v", d)
					}
					return
				}
				if mode == "expired" || mode == "UID changed" || mode == "host changed" {
					if d.Phase != marklogicv1.DynamicDrainPhaseBlocked || h.replicas() != 2 {
						t.Fatalf("expected a blocked reduction: %+v", d)
					}
					requestReversalRetry(t, h)
					step()
					d = h.drain()
					if d.Attempt != 2 || d.Target != original.Target || d.Checkpoint == nil || !d.Checkpoint.AuthorizedAt.Equal(cp.AuthorizedAt) ||
						d.Checkpoint.ReplicasFrom != 2 || d.Checkpoint.ReplicasTo != 1 || d.TrafficRestoreAuthorized || h.replicas() != 2 {
						t.Fatalf("retry changed the authorized target or reduction: %+v", d)
					}
					if mode != "expired" {
						step()
						d = h.drain()
						if d.Reason != drainReasonIdentityChanged || d.Target != original.Target || h.replicas() != 2 ||
							d.TrafficRestoreAuthorized || len(h.ml.removed) != 0 {
							t.Fatalf("identity drift was not blocked after retry: %+v", d)
						}
						return
					}
				}
				if h.replicas() == 2 {
					step()
				}
				if d := h.drain(); d.Phase != marklogicv1.DynamicDrainPhaseDeletingPod || d.TrafficRestoreAuthorized ||
					d.Target != original.Target || h.replicas() != 1 {
					t.Fatalf("authorized PVC reduction abandoned: %+v", d)
				}
				pod := readyDynamicPod(original.Target.PodName)
				if err := h.client.Delete(t.Context(), pod); err != nil {
					t.Fatal(err)
				}
				step()
				step()
				if h.drain().Phase != marklogicv1.DynamicDrainPhaseCompleted || h.replicas() != 1 || len(h.ml.removed) != 0 {
					t.Fatalf("planned retirement failed: %+v", h.drain())
				}
				step()
				if h.replicas() != desired {
					t.Fatal("growth has not resumed after completion")
				}
			})
		}
	}
}

func requestReversalRetry(t *testing.T, h *drainHarness) {
	t.Helper()
	g := h.group()
	g.Annotations = map[string]string{DynamicDrainRetryAnnotation: h.drain().OperationID + "/restore"}
	if err := h.client.Update(t.Context(), g); err != nil {
		t.Fatal(err)
	}
}
