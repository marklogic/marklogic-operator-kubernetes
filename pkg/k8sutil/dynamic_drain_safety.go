// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (oc *OperatorContext) workloadObserver() (mlmanage.WorkloadClient, error) {
	group := oc.MarklogicGroup
	user, password, err := oc.readCredentialSecret(group.Spec.SecretName)
	if err != nil {
		return nil, err
	}
	factory := oc.WorkloadClientFactory
	if factory == nil {
		factory = mlmanage.NewWorkloadClient
	}
	opts, err := oc.dynamicManagementOptions(user, password)
	if err != nil {
		return nil, err
	}
	return factory(opts), nil
}

func (p *drainPass) retirementAPI() (mlmanage.HostRetirementClient, error) {
	if p.oc.HostRetirementClientFactory != nil {
		return p.oc.retirementClient()
	}
	return p.client, nil
}

// freshAction reobserves work and identities at the action boundary. Persisted
// counters and timestamps are diagnostic evidence, never deletion permission.
func (p *drainPass) freshAction() (bool, *drainFailure) {
	return p.freshActionWithMode(false)
}

// Termination cleanup verifies the same identities and storage protection, but
// cannot promise graceful draining of a pod whose deletion has already begun.
func (p *drainPass) freshActionWithMode(terminating bool) (bool, *drainFailure) {
	fail := func(reason, message string) (bool, *drainFailure) {
		return false, &drainFailure{component: drainComponentKubernetes, reason: reason, message: message}
	}
	target := p.next.Target
	// HostPresent checks the selected target. A second row with the
	// same name or ID must prevent a reduction even when retaining PVCs.
	id, err := liveDynamicRemovalID(p.oc.MarklogicGroup, target.PodName, p.members)
	if err != nil {
		return fail(drainReasonIdentityChanged, err.Error())
	}
	if id != "" && id != target.HostID {
		return fail(drainReasonIdentityChanged, "listed member differs from the recorded drain target")
	}
	retirement, err := p.retirementAPI()
	if err != nil {
		return fail(drainReasonAuthenticationFailed, "reading retirement credentials: "+sanitizeDrainError(err))
	}
	ctx, cancel := context.WithTimeout(p.oc.Ctx, 30*time.Second)
	defer cancel()
	present, err := retirement.HostPresent(ctx, p.groupName, target.Hostname, target.HostID)
	if err != nil {
		return false, classifyMarkLogicFailure(err)
	}
	if present && p.membershipRemoved() {
		return fail(drainReasonIdentityChanged, "removed host reappeared before replica reduction")
	}
	if !terminating && !present && target.HostID != "" && (p.next.Checkpoint == nil || !p.next.Checkpoint.RemovalRequested || !p.mustRemoveMembership()) {
		return fail(drainReasonIdentityChanged, "host disappeared without recorded removal intent")
	}
	if !terminating && !present && target.HostID == "" {
		if _, failure := p.observeWork(); failure != nil {
			return false, failure
		}
	}
	if !terminating && present {
		work, failure := p.observeWork()
		if failure != nil {
			return false, failure
		}
		if !workIsZero(work) {
			return fail(drainReasonWaitingForWork, "waiting for target work: "+describeWork(work))
		}
	}
	group := &marklogicv1.MarklogicGroup{}
	if err := p.oc.drainReader().Get(ctx, client.ObjectKeyFromObject(p.oc.MarklogicGroup), group); err != nil {
		return fail(drainReasonIdentityChanged, "reading group before retirement: "+sanitizeDrainError(err))
	}
	if group.UID != p.oc.MarklogicGroup.UID || group.Generation != p.oc.MarklogicGroup.Generation ||
		group.DeletionTimestamp != nil || !reflect.DeepEqual(dynamicDrainRecord(group), p.prev) ||
		target.GroupUID != string(group.UID) || target.GroupName != resolvedMarkLogicGroupName(group) ||
		target.PVCBacked != isDynamicPVCBacked(group) {
		return fail(drainReasonIdentityChanged, "group configuration or retirement checkpoint changed")
	}
	if checkpoint := p.next.Checkpoint; checkpoint != nil && checkpoint.MembershipAction != "" {
		expected := membershipActionRetain
		if p.mustRemoveMembership() {
			expected = membershipActionRemove
		}
		if checkpoint.MembershipAction != expected {
			return fail(drainReasonIdentityChanged, "recorded membership action does not match the target storage mode")
		}
	}
	sts := &appsv1.StatefulSet{}
	if err := p.oc.drainReader().Get(ctx, client.ObjectKeyFromObject(p.sts), sts); err != nil {
		return fail(drainReasonIdentityChanged, "reading StatefulSet before retirement: "+sanitizeDrainError(err))
	}
	if string(sts.UID) != target.StatefulSetUID || !metav1.IsControlledBy(sts, group) ||
		sts.DeletionTimestamp != nil || sts.Spec.Replicas == nil || *sts.Spec.Replicas != p.next.HeldReplicas ||
		sts.Generation != p.sts.Generation || statefulSetOrdinalStart(sts)+*sts.Spec.Replicas-1 != target.Ordinal {
		return fail(drainReasonIdentityChanged, "StatefulSet identity, ownership or replica count changed")
	}
	p.sts = sts
	pod := &corev1.Pod{}
	if err := p.oc.drainReader().Get(ctx, client.ObjectKey{Namespace: group.Namespace, Name: target.PodName}, pod); err != nil {
		return fail(drainReasonIdentityChanged, "reading target before retirement: "+sanitizeDrainError(err))
	}
	// A target that never registered a host (verified absent above) may be Pending or Failed;
	// retiring it touches no MarkLogic state, and joins are held while the operation is active.
	unjoined := !present && target.HostID == ""
	if target.PodUID == "" || string(pod.UID) != target.PodUID || !metav1.IsControlledBy(pod, sts) ||
		(terminating && pod.DeletionTimestamp == nil) ||
		(!terminating && (pod.DeletionTimestamp != nil || (pod.Status.Phase != corev1.PodRunning && !unjoined))) {
		return fail(drainReasonIdentityChanged, "target pod identity, ownership or running state changed")
	}
	if err := p.verifyDrainParent(group); err != nil {
		return fail(drainReasonIdentityChanged, sanitizeDrainError(err))
	}
	retained, err := p.oc.ensureDynamicRetirementPVCs(p.oc.drainReader(), sts, pod)
	if err != nil {
		return fail(drainReasonPVCNotRetained, sanitizeDrainError(err))
	}
	if !retained {
		return fail(drainReasonPVCNotRetained, "waiting for Retain policies and removal of unsafe PVC owner references")
	}
	if terminating {
		return !present, nil
	}
	proxy, failure := p.observeHAProxyExclusion(true)
	if failure != nil {
		return false, failure
	}
	if !proxy.settled() {
		return fail(drainReasonHAProxyVerificationFailed, proxy.Message)
	}
	if p.deadlinePassed() {
		return fail(drainReasonTimedOut, "the deadline passed during action verification; retirement is not authorized")
	}
	return !present, nil
}

func (p *drainPass) actionFailure(failure *drainFailure, resume marklogicv1.DynamicDrainPhase) result.ReconcileResult {
	if failure.reason == drainReasonWaitingForWork {
		if p.next.Checkpoint != nil && !p.next.Checkpoint.RemovalRequested {
			// Keep the exact reduction and its target across retries and
			// replica reversals. Neither the old gates nor the patch permit
			// can be reused when work has resumed.
			p.next.Checkpoint.AuthorizedAt = nil
			p.next.Checkpoint.DrainVerifiedAt = nil
		}
		p.transition(marklogicv1.DynamicDrainPhaseWaitingForWork, "", failure.message)
		return p.persist(p.poll)
	}
	return p.block(*failure, resume)
}

func (p *drainPass) verifyDrainParent(group *marklogicv1.MarklogicGroup) error {
	target := p.next.Target
	parent, err := p.oc.owningCluster()
	if err != nil {
		return err
	}
	if parent == nil {
		if target.ClusterUID != "" {
			return fmt.Errorf("parent cluster ownership disappeared")
		}
		return nil
	}
	if string(parent.UID) != target.ClusterUID || parent.Name != target.ClusterName || parent.DeletionTimestamp != nil {
		return fmt.Errorf("parent cluster identity changed")
	}
	for _, entry := range parent.Spec.MarkLogicGroups {
		if entry != nil && entry.Name == group.Spec.Name {
			replicas, err := dynamicGroupReplicaIntent(parent, entry, group)
			if err == nil && replicas == desiredDynamicReplicas(group) {
				return nil
			}
			break
		}
	}
	return fmt.Errorf("parent and group replica intent do not match")
}

func (p *drainPass) awaitingRetainedPod() bool {
	target := p.next.Target
	return target.PodUID == "" && target.PVCBacked && target.HostID != ""
}

// verifyReadyTarget verifies the same live owners, Pod and online membership
// for the first binding of a retained Pod and for traffic restoration.
func (p *drainPass) verifyReadyTarget(hostID string) error {
	ctx, cancel := context.WithTimeout(p.oc.Ctx, 30*time.Second)
	defer cancel()
	target := p.next.Target
	group := &marklogicv1.MarklogicGroup{}
	if err := p.oc.drainReader().Get(ctx, client.ObjectKeyFromObject(p.oc.MarklogicGroup), group); err != nil {
		return err
	}
	if string(group.UID) != target.GroupUID || group.Generation != p.oc.MarklogicGroup.Generation || group.DeletionTimestamp != nil ||
		target.GroupName != resolvedMarkLogicGroupName(group) || target.PVCBacked != isDynamicPVCBacked(group) ||
		target.Hostname != dynamicPodFQDN(group, target.PodName) || validateDrainRecord(p.prev, dynamicDrainRecord(group)) != nil {
		return fmt.Errorf("group changed during drain target verification")
	}
	if err := p.verifyDrainParent(group); err != nil {
		return err
	}
	sts := &appsv1.StatefulSet{}
	if err := p.oc.drainReader().Get(ctx, client.ObjectKey{Namespace: group.Namespace, Name: group.Spec.Name}, sts); err != nil {
		return err
	}
	if string(sts.UID) != target.StatefulSetUID || !metav1.IsControlledBy(sts, group) || sts.DeletionTimestamp != nil {
		return fmt.Errorf("StatefulSet changed during drain target verification")
	}
	if target.PodUID == "" {
		// A retained registration may precede its Pod. Only bind that
		// registration, never a replacement for a previously bound UID.
		pod := p.findPod(target.PodName)
		if !p.awaitingRetainedPod() || hostID != target.HostID || p.retirementCommitted() || p.next.TrafficRestoreAuthorized ||
			sts.Spec.Replicas == nil || *sts.Spec.Replicas != p.next.HeldReplicas ||
			target.Ordinal != statefulSetOrdinalStart(sts)+*sts.Spec.Replicas-1 || target.PodName != fmt.Sprintf("%s-%d", sts.Name, target.Ordinal) ||
			pod == nil || pod.UID == "" || pod.DeletionTimestamp != nil || !metav1.IsControlledBy(pod, sts) || !isPodLocallyReady(pod) {
			return fmt.Errorf("the retained target has no verified ready pod; traffic stays excluded")
		}
		target.PodUID = string(pod.UID)
	}
	verifyPod := func() error {
		pod := &corev1.Pod{}
		if err := p.oc.drainReader().Get(ctx, client.ObjectKey{Namespace: group.Namespace, Name: p.next.Target.PodName}, pod); err != nil {
			return err
		}
		if string(pod.UID) != target.PodUID || !metav1.IsControlledBy(pod, sts) ||
			pod.DeletionTimestamp != nil || !isPodLocallyReady(pod) {
			return fmt.Errorf("the target is not the same ready pod; traffic stays excluded")
		}
		return nil
	}
	if err := verifyPod(); err != nil {
		return err
	}
	retirement, err := p.retirementAPI()
	if err != nil {
		return err
	}
	present, err := retirement.HostPresent(ctx, p.groupName, target.Hostname, hostID)
	if err != nil {
		return err
	}
	if !present {
		return fmt.Errorf("target membership is not confirmed; traffic stays excluded")
	}
	online, err := p.client.GetHostOnline(ctx, hostID)
	if err != nil {
		return err
	}
	if !online {
		return fmt.Errorf("target is not confirmed online; traffic stays excluded")
	}
	if err := verifyPod(); err != nil {
		return err
	}
	p.next.Target.PodUID, p.next.Target.HostID = target.PodUID, hostID
	return nil
}

func validateDrainRecord(record *marklogicv1.DynamicDrainStatus, actual *marklogicv1.DynamicDrainStatus) error {
	expectedJSON, err := json.Marshal(record)
	if err != nil {
		return err
	}
	actualJSON, err := json.Marshal(actual)
	if err != nil {
		return err
	}
	if string(expectedJSON) != string(actualJSON) {
		return fmt.Errorf("drain checkpoint was not preserved; install the updated native or Helm CRDs")
	}
	return nil
}
