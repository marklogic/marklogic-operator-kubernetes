// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"fmt"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (oc *OperatorContext) drainReader() client.Reader {
	if oc.APIReader != nil {
		return oc.APIReader
	}
	return oc.Client
}

func legacyDynamicDrain(d *marklogicv1.DynamicDrainStatus) bool {
	return d != nil && (d.Phase == dynamicDrainPrepared || d.Phase == dynamicDrainRemovingHost ||
		(d.OperationID == "" && (d.PodUID != "" || d.FromReplicas > 0)))
}

func (oc *OperatorContext) migrateLegacyDynamicDrain() result.ReconcileResult {
	if !legacyDynamicDrain(dynamicDrainRecord(oc.MarklogicGroup)) {
		return result.Continue()
	}
	group := &marklogicv1.MarklogicGroup{}
	if err := oc.drainReader().Get(oc.Ctx, client.ObjectKeyFromObject(oc.MarklogicGroup), group); err != nil {
		return result.Error(err)
	}
	oc.MarklogicGroup = group
	d := dynamicDrainRecord(group)
	if !legacyDynamicDrain(d) {
		return result.RequeueSoon(1)
	}
	fail := func(message string) result.ReconcileResult {
		if err := oc.setDynamicDrainCondition(DynamicDrainBlockedCondition, metav1.ConditionTrue, drainReasonIdentityChanged, message); err != nil {
			return result.Error(err)
		}
		return result.Error(fmt.Errorf("legacy drain migration blocked: %s", message))
	}
	if d.FromReplicas < 1 || d.PodUID == "" || d.StatefulSetUID == "" || d.ClusterUID == "" || d.HostID == "" ||
		d.PodName != fmt.Sprintf("%s-%d", group.Spec.Name, d.FromReplicas-1) ||
		d.Hostname != dynamicPodFQDN(group, d.PodName) || d.GroupName != resolvedMarkLogicGroupName(group) ||
		d.PVCBacked != isDynamicPVCBacked(group) || !group.Spec.IsDynamic ||
		(d.Phase != dynamicDrainPrepared && d.Phase != dynamicDrainRemovingHost && d.Phase != dynamicDrainDeletingPod) {
		return fail("checkpoint identity, storage mode or phase is incomplete or changed")
	}
	sts := &appsv1.StatefulSet{}
	if err := oc.drainReader().Get(oc.Ctx, types.NamespacedName{Namespace: group.Namespace, Name: group.Spec.Name}, sts); err != nil {
		return result.Error(err)
	}
	if sts.UID != d.StatefulSetUID || !metav1.IsControlledBy(sts, group) || sts.DeletionTimestamp != nil || sts.Spec.Replicas == nil ||
		(*sts.Spec.Replicas != d.FromReplicas && (d.Phase != dynamicDrainDeletingPod || *sts.Spec.Replicas != d.FromReplicas-1)) {
		return fail("StatefulSet identity or replica count does not match the recorded reduction")
	}
	parent, err := oc.owningCluster()
	if err != nil {
		return result.Error(err)
	}
	if parent == nil || parent.UID != d.ClusterUID || parent.Name != d.ClusterName {
		return fail("parent cluster identity changed")
	}
	pod := &corev1.Pod{}
	if err := oc.drainReader().Get(oc.Ctx, types.NamespacedName{Namespace: group.Namespace, Name: d.PodName}, pod); err != nil {
		if !apierrors.IsNotFound(err) || *sts.Spec.Replicas == d.FromReplicas {
			return result.Error(err)
		}
	} else if pod.UID != d.PodUID || !metav1.IsControlledBy(pod, sts) {
		return fail("target pod was replaced or its ownership changed")
	}
	now := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	timeout, _ := oc.dynamicDrainSettings()
	deadline := metav1.NewTime(now.Add(timeout))
	next := d.DeepCopy()
	next.OperationID, next.Attempt = newDrainOperationID(d.PodName), 1
	next.ObservedGeneration, next.RequestedReplicas, next.HeldReplicas = group.Generation, desiredDynamicReplicas(group), d.FromReplicas
	next.StartedAt, next.Deadline, next.LastTransitionTime = &now, &deadline, &now
	next.TimeoutSeconds = int32(timeout / time.Second)
	next.Target = marklogicv1.DynamicDrainTarget{
		PodName: d.PodName, PodUID: string(d.PodUID), Ordinal: d.FromReplicas - 1, Hostname: d.Hostname, HostID: d.HostID,
		StatefulSetUID: string(d.StatefulSetUID), GroupUID: string(group.UID), GroupName: d.GroupName,
		ClusterName: d.ClusterName, ClusterUID: string(d.ClusterUID), PVCBacked: d.PVCBacked,
	}
	next.Phase = marklogicv1.DynamicDrainPhaseDrainingHAProxy
	if d.Phase != dynamicDrainPrepared {
		action := membershipActionRemove
		if d.PVCBacked {
			action = membershipActionRetain
		}
		next.Checkpoint = &marklogicv1.DynamicDrainRetirementRecord{
			DrainVerifiedAt: &now, MembershipAction: action, RemovalRequested: !d.PVCBacked,
		}
		next.Phase = marklogicv1.DynamicDrainPhaseRetiringHost
		if d.Phase == dynamicDrainDeletingPod {
			next.Phase = marklogicv1.DynamicDrainPhaseDeletingPod
			next.Checkpoint.AuthorizedAt = &now
			next.Checkpoint.MembershipConfirmedAt = &now
			next.Checkpoint.ReplicasFrom, next.Checkpoint.ReplicasTo = d.FromReplicas, d.FromReplicas-1
		}
	}
	write := func(record *marklogicv1.DynamicDrainStatus) error {
		current := oc.MarklogicGroup.Status.Dynamic
		return oc.writeDynamicStatus(current.Phase, current.Reason, "legacy drain migrated; fresh verification required before further actions",
			current.BootstrapReady, current.Configured, current.DynamicHostsEnabled, current.DesiredReplicas,
			current.LocalReadyReplicas, current.ReadyReplicas, current.Hosts, record)
	}
	if next.Phase != d.Phase {
		staged := next.DeepCopy()
		staged.Phase = d.Phase
		// Preserve the legacy phase until the new identity and intent survive a schema round-trip.
		if err := write(staged); err != nil {
			return result.Error(err)
		}
	}
	if err := write(next); err != nil {
		return result.Error(err)
	}
	return result.RequeueSoon(1)
}
