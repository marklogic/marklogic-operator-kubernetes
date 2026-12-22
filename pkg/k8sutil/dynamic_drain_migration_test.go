// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"errors"
	"fmt"
	"testing"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func installLegacyDrain(t *testing.T, h *drainHarness, phase marklogicv1.DynamicDrainPhase) {
	t.Helper()
	parent := drainCluster(false)
	parent.Spec.MarkLogicGroups[0].Replicas = ptr.To(int32(1))
	if err := h.client.Create(context.Background(), parent); err != nil {
		t.Fatal(err)
	}
	group := h.group()
	group.OwnerReferences = []metav1.OwnerReference{marklogicClusterAsOwner(parent)}
	if err := h.client.Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
	group = h.group()
	group.Status.Dynamic.Drain = &marklogicv1.DynamicDrainStatus{
		Phase: phase, PodName: "dynamic-1", PodUID: "dynamic-1-uid", Hostname: drainPodFQDN("dynamic-1"),
		HostID: "1001", GroupName: "dynamic", StatefulSetUID: "sts-uid", ClusterName: "ml",
		ClusterUID: "cluster-uid", FromReplicas: 2, PVCBacked: h.pvc, ObservedAt: metav1.Now(),
	}
	if err := h.client.Status().Update(context.Background(), group); err != nil {
		t.Fatal(err)
	}
}

func TestDynamicDrainMigratesLegacyCheckpointsWithoutDuplicateReduction(t *testing.T) {
	for _, pvc := range []bool{false, true} {
		for _, phase := range []marklogicv1.DynamicDrainPhase{dynamicDrainPrepared, dynamicDrainRemovingHost, dynamicDrainDeletingPod} {
			for _, applied := range []bool{false, true} {
				if applied && phase != dynamicDrainDeletingPod {
					continue
				}
				t.Run(fmt.Sprintf("%s/PVC=%t/applied=%t", phase, pvc, applied), func(t *testing.T) {
					h := newDrainHarness(t, 2, 1, pvc)
					installLegacyDrain(t, h, phase)
					if !pvc && phase != dynamicDrainPrepared {
						h.ml.members = h.ml.members[:1] // DELETE succeeded before the old operator stopped.
					}
					if applied {
						sts := &appsv1.StatefulSet{}
						if err := h.client.Get(context.Background(), types.NamespacedName{Name: "dynamic", Namespace: drainTestNamespace}, sts); err != nil {
							t.Fatal(err)
						}
						sts.Spec.Replicas = ptr.To(int32(1))
						if err := h.client.Update(context.Background(), sts); err != nil {
							t.Fatal(err)
						}
					}
					before := h.replicas()
					step, _ := h.pass()
					if _, err := step.Output(); err != nil {
						t.Fatal(err)
					}
					migrated := h.drain()
					if migrated.OperationID == "" || migrated.Target.PodUID != "dynamic-1-uid" || h.replicas() != before || len(h.ml.removed) != 0 {
						t.Fatalf("migration changed the target or had side effects: %+v", migrated)
					}
					op := migrated.OperationID
					h.runUntil(marklogicv1.DynamicDrainPhaseDeletingPod, 12)
					h.pass()
					h.pass()
					if h.replicas() != 1 || h.drain().OperationID != op {
						t.Fatalf("recorded reduction was lost or repeated: %+v", h.drain())
					}
					h.deletePod("dynamic-1")
					h.runUntil(marklogicv1.DynamicDrainPhaseCompleted, 3)
					wantRemovals := 0
					if phase == dynamicDrainPrepared && !pvc {
						wantRemovals = 1
					}
					if h.replicas() != 1 || len(h.ml.removed) != wantRemovals {
						t.Fatalf("unexpected retirement effects: replicas=%d removals=%v", h.replicas(), h.ml.removed)
					}
				})
			}
		}
	}
}

func TestDynamicDrainMigrationPreservesInvalidOrUnwritableCheckpoint(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprint("invalid=", invalid), func(t *testing.T) {
			h := newDrainHarness(t, 2, 1, false)
			installLegacyDrain(t, h, dynamicDrainRemovingHost)
			if invalid {
				h.updateDrain(func(d *marklogicv1.DynamicDrainStatus) { d.PodUID = "replaced-pod" })
			} else {
				h.failNext = func(client.Object) error { return errors.New("status unavailable") }
			}
			before := h.drain().DeepCopy()
			step, _ := h.pass()
			if _, err := step.Output(); err == nil {
				t.Fatal("migration failure must be surfaced")
			}
			if err := validateDrainRecord(before, h.drain()); err != nil || h.replicas() != 2 || len(h.ml.removed) != 0 {
				t.Fatal("failed migration lost its original checkpoint or performed retirement")
			}
		})
	}
}

func TestDynamicDrainMigrationDetectsPrunedCanonicalFields(t *testing.T) {
	h := newDrainHarness(t, 2, 1, false)
	installLegacyDrain(t, h, dynamicDrainRemovingHost)
	h.failNext = func(obj client.Object) error {
		if group, ok := obj.(*marklogicv1.MarklogicGroup); ok && group.Status.Dynamic.Drain != nil {
			group.Status.Dynamic.Drain.OperationID = ""
			group.Status.Dynamic.Drain.Target = marklogicv1.DynamicDrainTarget{}
			group.Status.Dynamic.Drain.Checkpoint = nil
		}
		return nil
	}
	step, _ := h.pass()
	if _, err := step.Output(); err == nil {
		t.Fatal("API pruning must surface a failed checkpoint round-trip")
	}
	record := h.drain()
	if record.Phase != dynamicDrainRemovingHost || record.PodUID != "dynamic-1-uid" || record.FromReplicas != 2 || record.HostID != "1001" ||
		h.replicas() != 2 || len(h.ml.removed) != 0 {
		t.Fatal("pruning must preserve legacy recovery identity without retirement side effects")
	}
	h.failNext = nil
	step, _ = h.pass()
	if _, err := step.Output(); err != nil || h.drain().OperationID == "" ||
		h.drain().Phase != marklogicv1.DynamicDrainPhaseRetiringHost || h.replicas() != 2 || len(h.ml.removed) != 0 {
		t.Fatal("migration must recover after the schema is repaired without side effects")
	}
}
