// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"fmt"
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
