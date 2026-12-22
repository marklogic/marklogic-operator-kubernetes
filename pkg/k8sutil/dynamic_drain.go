// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// DynamicDrainRetryAnnotation requests a new attempt of a blocked operation. Its value is
	// "<operationId>/<unique-token>". It never authorizes forced deletion.
	DynamicDrainRetryAnnotation = "marklogic.progress.com/drain-retry"

	DynamicDrainInProgressCondition = "DynamicDrainInProgress"
	DynamicDrainBlockedCondition    = "DynamicDrainBlocked"
	DynamicDrainReadyCondition      = "DynamicDrainReady"

	defaultDrainTimeoutSeconds      = int32(300)
	defaultDrainPollIntervalSeconds = int32(5)
	minDrainTimeoutSeconds          = int32(10)
	maxDrainTimeoutSeconds          = int32(86400)
	maxDrainPollIntervalSeconds     = int32(60)
	drainMaxBackoff                 = 30 * time.Second

	dynamicReasonScaleIn = "DynamicScaleIn"

	membershipActionRemove = "Remove"
	membershipActionRetain = "Retain"

	// Normal event reasons.
	drainReasonStarted               = "DynamicDrainStarted"
	drainReasonHAProxyDrained        = "DynamicHAProxyDrained"
	drainReasonWaitingForWork        = "DynamicDrainWaitingForWork"
	drainReasonReady                 = "DynamicDrainReady"
	drainReasonHostRetired           = "DynamicHostRetired"
	drainReasonPodDeletionAuthorized = "DynamicPodDeletionAuthorized"
	drainReasonCompleted             = "DynamicDrainCompleted"
	drainReasonRecovered             = "DynamicDrainRecovered"
	drainReasonRetryRequested        = "DynamicDrainRetryRequested"
	drainReasonCancelling            = "DynamicDrainCancelling"
	drainReasonCancelled             = "DynamicDrainCancelled"

	// Failure reasons, also emitted as Warning events.
	drainReasonHAProxyVerificationFailed = "DynamicHAProxyVerificationFailed"
	drainReasonMarkLogicUnavailable      = "DynamicMarkLogicStatusUnavailable"
	drainReasonStatusIncomplete          = "DynamicDrainStatusIncomplete"
	drainReasonAuthenticationFailed      = "DynamicDrainAuthenticationFailed"
	drainReasonIdentityChanged           = "DynamicDrainIdentityChanged"
	drainReasonHostRetirementFailed      = "DynamicHostRetirementFailed"
	drainReasonPodDeletionFailed         = "DynamicPodDeletionFailed"
	drainReasonTimedOut                  = "DynamicDrainTimedOut"
	drainReasonCancellationFailed        = "DynamicDrainCancellationFailed"
	drainReasonPVCNotRetained            = "DynamicDrainPVCNotRetained"
	drainReasonUnplannedTermination      = "DynamicDrainUnplannedTermination"

	drainComponentHAProxy    = "HAProxy"
	drainComponentMarkLogic  = "MarkLogic"
	drainComponentKubernetes = "Kubernetes"
)

// drainFailure is a sanitized reason for entering Blocked.
type drainFailure struct {
	component string
	reason    string
	message   string
}

// latchedDrainReason reports whether a blocked operation needs an explicit retry or cancellation.
func latchedDrainReason(reason string) bool {
	return reason == drainReasonTimedOut || reason == drainReasonIdentityChanged
}

type drainEvent struct {
	eventType string
	reason    string
	message   string
}

// drainPass is one reconcile pass of the planned scale-in state machine.
type drainPass struct {
	oc          *OperatorContext
	client      mlmanage.Client
	clusterName string
	groupName   string
	desired     int32
	pods        []corev1.Pod
	members     []mlmanage.GroupHost
	hosts       []marklogicv1.DynamicHostStatus
	localReady  int32
	ready       int32
	sts         *appsv1.StatefulSet
	now         time.Time
	timeout     time.Duration
	poll        time.Duration
	prev        *marklogicv1.DynamicDrainStatus
	next        *marklogicv1.DynamicDrainStatus
	events      []drainEvent
}

func (oc *OperatorContext) dynamicDrainSettings() (timeout, poll time.Duration) {
	timeoutSeconds, pollSeconds := defaultDrainTimeoutSeconds, defaultDrainPollIntervalSeconds
	if config := oc.MarklogicGroup.Spec.Dynamic; config != nil {
		if config.DrainTimeoutSeconds != nil {
			timeoutSeconds = min(max(*config.DrainTimeoutSeconds, minDrainTimeoutSeconds), maxDrainTimeoutSeconds)
		}
		if config.DrainPollIntervalSeconds != nil {
			pollSeconds = min(max(*config.DrainPollIntervalSeconds, 1), maxDrainPollIntervalSeconds)
		}
	}
	return time.Duration(timeoutSeconds) * time.Second, time.Duration(pollSeconds) * time.Second
}

func statefulSetReplicas(sts *appsv1.StatefulSet) int32 {
	if sts.Spec.Replicas == nil {
		return 1
	}
	return *sts.Spec.Replicas
}

func statefulSetOrdinalStart(sts *appsv1.StatefulSet) int32 {
	if sts.Spec.Ordinals == nil {
		return 0
	}
	return sts.Spec.Ordinals.Start
}

// reconcileDynamicDrain runs the planned scale-in state machine. It reports false when no planned
// scale-in is requested or active, so the regular lifecycle continues.
func (oc *OperatorContext) reconcileDynamicDrain(groupClient mlmanage.Client, clusterName, groupName string, desired int32, pods []corev1.Pod, members []mlmanage.GroupHost, hosts []marklogicv1.DynamicHostStatus, localReady, ready int32) (result.ReconcileResult, bool) {
	prev := dynamicDrainRecord(oc.MarklogicGroup)
	if legacyDynamicDrain(prev) {
		return oc.migrateLegacyDynamicDrain(), true
	}
	active := prev != nil && !dynamicDrainTerminal(prev.Phase)

	sts := &appsv1.StatefulSet{}
	if err := oc.drainReader().Get(oc.Ctx, types.NamespacedName{Name: oc.MarklogicGroup.Spec.Name, Namespace: oc.MarklogicGroup.Namespace}, sts); err != nil {
		if apierrors.IsNotFound(err) && !active {
			return result.Continue(), false
		}
		if !apierrors.IsNotFound(err) {
			return result.Error(err), true
		}
		sts = nil
	}
	if !active && (sts == nil || statefulSetReplicas(sts) <= desired) {
		return result.Continue(), false
	}

	timeout, poll := oc.dynamicDrainSettings()
	pass := &drainPass{
		oc: oc, client: groupClient, clusterName: clusterName, groupName: groupName, desired: desired,
		pods: pods, members: members, hosts: hosts, localReady: localReady, ready: ready, sts: sts,
		now: time.Now(), timeout: timeout, poll: poll, prev: prev,
	}
	if !active {
		return pass.start(), true
	}
	pass.next = prev.DeepCopy()
	pass.next.RequestedReplicas = desired
	pass.next.ObservedGeneration = oc.MarklogicGroup.Generation
	return pass.advance(), true
}

func newDrainOperationID(podName string) string {
	random := make([]byte, 4)
	if _, err := rand.Read(random); err != nil {
		return fmt.Sprintf("%s-%d", podName, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s-%s", podName, hex.EncodeToString(random))
}

func (p *drainPass) findPod(name string) *corev1.Pod {
	return findDynamicPodByName(p.pods, name)
}

func (p *drainPass) targetMember() (mlmanage.GroupHost, bool) {
	return findGroupHostForPod(p.next.Target.PodName, p.next.Target.Hostname, p.members)
}

// An ambiguous listing cannot select a member for removal, but every
// reference to the retired name or ID prevents confirming its absence.
func (p *drainPass) targetStillListed() bool {
	target := p.next.Target
	for _, member := range p.members {
		if strings.EqualFold(hostnameToPodName(member.Name), target.PodName) ||
			(target.HostID != "" && strings.TrimSpace(member.HostID) == target.HostID) {
			return true
		}
	}
	return false
}

func (p *drainPass) mustRemoveMembership() bool {
	return !isDynamicPVCBacked(p.oc.MarklogicGroup)
}

func (p *drainPass) start() result.ReconcileResult {
	parent, err := p.oc.owningCluster()
	if err != nil {
		return result.Error(err)
	}
	current := statefulSetReplicas(p.sts)
	ordinal := statefulSetOrdinalStart(p.sts) + current - 1
	podName := fmt.Sprintf("%s-%d", p.sts.Name, ordinal)
	now := metav1.NewTime(p.now)
	deadline := metav1.NewTime(p.now.Add(p.timeout))
	p.next = &marklogicv1.DynamicDrainStatus{
		OperationID:        newDrainOperationID(podName),
		Attempt:            1,
		ObservedGeneration: p.oc.MarklogicGroup.Generation,
		RequestedReplicas:  p.desired,
		HeldReplicas:       current,
		Target: marklogicv1.DynamicDrainTarget{
			PodName: podName, Ordinal: ordinal, Hostname: dynamicPodFQDN(p.oc.MarklogicGroup, podName),
			StatefulSetUID: string(p.sts.UID),
			GroupUID:       string(p.oc.MarklogicGroup.UID), GroupName: p.groupName, PVCBacked: isDynamicPVCBacked(p.oc.MarklogicGroup),
		},
		Phase:              marklogicv1.DynamicDrainPhasePending,
		TimeoutSeconds:     int32(p.timeout / time.Second),
		StartedAt:          &now,
		Deadline:           &deadline,
		LastTransitionTime: &now,
		Message:            "target selected; StatefulSet replicas are held",
	}
	if parent != nil {
		p.next.Target.ClusterName, p.next.Target.ClusterUID = parent.Name, string(parent.UID)
	}
	if pod := p.findPod(podName); pod != nil {
		p.next.Target.PodUID = string(pod.UID)
	}
	if member, found := p.targetMember(); found {
		p.next.Target.HostID = member.HostID
	}
	p.event(corev1.EventTypeNormal, drainReasonStarted, fmt.Sprintf("planned scale-in from %d to %d replicas started; StatefulSet replicas held at %d", current, p.desired, current))
	return p.persist(time.Second)
}

// advance processes one step of an active operation.
func (p *drainPass) advance() result.ReconcileResult {
	if cp := p.next.Checkpoint; recordedReduction(cp) &&
		(cp.ReplicasFrom < 1 || cp.ReplicasFrom != p.next.HeldReplicas || cp.ReplicasTo != cp.ReplicasFrom-1) {
		p.next.TrafficRestoreAuthorized = false
		return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonStatusIncomplete,
			message: "the recorded authorization does not reduce the held replicas by one"}, marklogicv1.DynamicDrainPhaseDeletingPod)
	}
	// An earlier controller could start cancelling a retained target after
	// authorizing its reduction. Reinstate exclusion before rechecking it.
	if recordedReduction(p.next.Checkpoint) && (p.next.Phase == marklogicv1.DynamicDrainPhaseCancelling ||
		p.next.ResumePhase == marklogicv1.DynamicDrainPhaseCancelling) {
		p.next.TrafficRestoreAuthorized = false
		resume := marklogicv1.DynamicDrainPhaseWaitingForWork
		if p.reductionAuthorized() {
			resume = marklogicv1.DynamicDrainPhaseDeletingPod
		}
		if p.next.Phase == marklogicv1.DynamicDrainPhaseBlocked {
			// Keep the block and any requirement for explicit retry.
			p.next.ResumePhase = resume
			return p.persist(time.Second)
		}
		p.next.ResumePhase, p.next.NextRetryAt, p.next.LastError = "", nil, nil
		p.transition(resume, "", "revalidating the original reduction")
		return p.persist(time.Second)
	}
	if step, handled := p.checkUnplannedTermination(); handled {
		return step
	}
	if step, handled := p.consumeRetryToken(); handled {
		return step
	}
	if p.next.Phase == marklogicv1.DynamicDrainPhaseBlocked {
		return p.advanceBlocked()
	}
	return p.runPhase(p.next.Phase, false)
}

// runPhase executes a phase handler. recovering is true when Blocked retries its resume phase.
func (p *drainPass) runPhase(phase marklogicv1.DynamicDrainPhase, recovering bool) result.ReconcileResult {
	if phase == marklogicv1.DynamicDrainPhaseCancelling {
		return p.cancelling(recovering)
	}
	if step, handled := p.checkCancellation(); handled {
		return step
	}
	if !p.reductionApplied() && !p.targetTerminating() && p.deadlinePassed() {
		return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonTimedOut,
			message: fmt.Sprintf("drain did not complete within %ds; deletion is not authorized", p.next.TimeoutSeconds)}, phase)
	}
	if failure := p.verifyIdentity(phase); failure != nil {
		return p.block(*failure, phase)
	}
	switch phase {
	case marklogicv1.DynamicDrainPhasePending:
		return p.pending(recovering)
	case marklogicv1.DynamicDrainPhaseDrainingHAProxy:
		return p.drainingHAProxy(recovering)
	case marklogicv1.DynamicDrainPhaseWaitingForWork:
		return p.waitingForWork(recovering)
	case marklogicv1.DynamicDrainPhaseRetiringHost:
		return p.retiringHost(recovering)
	case marklogicv1.DynamicDrainPhaseDeletingPod:
		return p.deletingPod(recovering)
	default:
		return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonIdentityChanged,
			message: fmt.Sprintf("unknown drain phase %q", phase)}, marklogicv1.DynamicDrainPhasePending)
	}
}

func (p *drainPass) deadlinePassed() bool {
	return p.next.Deadline != nil && !time.Now().Before(p.next.Deadline.Time)
}

// Only authorization writes the from/to pair. Keep that intent if new
// work revokes permission to patch, including a reduction from one to zero.
// A Retain confirmation alone may predate the first authorization.
func recordedReduction(cp *marklogicv1.DynamicDrainRetirementRecord) bool {
	return cp != nil && (cp.AuthorizedAt != nil || cp.ReplicasFrom != 0 || cp.ReplicasTo != 0)
}

func (p *drainPass) retirementCommitted() bool {
	return drainRetirementCommitted(p.next)
}

func drainRetirementCommitted(d *marklogicv1.DynamicDrainStatus) bool {
	cp := d.Checkpoint
	return d.UnplannedTermination || recordedReduction(cp) || (cp != nil && cp.RemovalRequested) || membershipRemovalConfirmed(cp)
}

func (p *drainPass) reductionAuthorized() bool {
	return p.next.Checkpoint != nil && p.next.Checkpoint.AuthorizedAt != nil
}

// membershipRemoved is true once the target's host was confirmed removed from the cluster, after
// which the host can no longer receive work.
func (p *drainPass) membershipRemoved() bool {
	return membershipRemovalConfirmed(p.next.Checkpoint)
}

func membershipRemovalConfirmed(checkpoint *marklogicv1.DynamicDrainRetirementRecord) bool {
	return checkpoint != nil && checkpoint.MembershipAction == membershipActionRemove && checkpoint.MembershipConfirmedAt != nil
}

// targetTerminating is true when the bound target pod is already being deleted, so completing
// its cleanup cannot disrupt work that a drain would protect.
func (p *drainPass) targetTerminating() bool {
	pod := p.findPod(p.next.Target.PodName)
	return pod != nil && pod.DeletionTimestamp != nil && (p.next.Target.PodUID == "" || string(pod.UID) == p.next.Target.PodUID)
}

// reductionApplied is true once the authorized replica reduction has been applied, after which only
// the outcome is observed.
func (p *drainPass) reductionApplied() bool {
	checkpoint := p.next.Checkpoint
	return p.reductionAuthorized() && p.sts != nil &&
		string(p.sts.UID) == p.next.Target.StatefulSetUID && statefulSetReplicas(p.sts) == checkpoint.ReplicasTo
}

// targetRequired reports whether the desired replica count still requires removing the target.
func (p *drainPass) targetRequired() bool {
	start := int32(0)
	if p.sts != nil {
		start = statefulSetOrdinalStart(p.sts)
	}
	return p.next.Target.Ordinal-start >= p.desired
}

func (p *drainPass) verifyIdentity(phase marklogicv1.DynamicDrainPhase) *drainFailure {
	target := p.next.Target
	identity := func(format string, args ...any) *drainFailure {
		return &drainFailure{component: drainComponentKubernetes, reason: drainReasonIdentityChanged, message: fmt.Sprintf(format, args...)}
	}
	if p.sts == nil {
		return identity("StatefulSet %s no longer exists", p.oc.MarklogicGroup.Spec.Name)
	}
	if target.StatefulSetUID != string(p.sts.UID) {
		return identity("StatefulSet %s was replaced", p.sts.Name)
	}
	if target.GroupUID != string(p.oc.MarklogicGroup.UID) || !metav1.IsControlledBy(p.sts, p.oc.MarklogicGroup) {
		return identity("group identity or StatefulSet ownership changed")
	}
	pod := p.findPod(target.PodName)
	switch {
	case pod != nil && target.PodUID != "" && string(pod.UID) != target.PodUID:
		return identity("pod %s was replaced (UID %s, expected %s)", target.PodName, pod.UID, target.PodUID)
	case pod == nil && target.PodUID != "" && phase != marklogicv1.DynamicDrainPhaseDeletingPod:
		return identity("pod %s disappeared before its deletion was authorized", target.PodName)
	}
	if target.HostID != "" && !p.membershipRemoved() {
		member, found := p.targetMember()
		if found && member.HostID != target.HostID {
			return identity("host %s now has MarkLogic host ID %s, expected %s", target.Hostname, member.HostID, target.HostID)
		}
		if !found && phase != marklogicv1.DynamicDrainPhaseRetiringHost && phase != marklogicv1.DynamicDrainPhaseDeletingPod {
			return identity("host %s (%s) left the MarkLogic cluster before retirement", target.Hostname, target.HostID)
		}
	}
	return nil
}

// checkCancellation moves a not yet committed operation to Cancelling when the target is no longer
// required to be removed.
func (p *drainPass) checkCancellation() (result.ReconcileResult, bool) {
	if p.targetRequired() || p.retirementCommitted() {
		return result.Continue(), false
	}
	phase := p.next.Phase
	if phase == marklogicv1.DynamicDrainPhaseBlocked {
		phase = p.next.ResumePhase
	}
	checkpoint := p.next.Checkpoint
	if checkpoint != nil && checkpoint.MembershipAction == membershipActionRemove &&
		(phase == marklogicv1.DynamicDrainPhaseRetiringHost || phase == marklogicv1.DynamicDrainPhaseDeletingPod) {
		// A removal may have been sent before the pass that would confirm it ended; a host that
		// has left the cluster is retired and cannot be restored by cancelling.
		if _, found := p.targetMember(); !found && p.next.Target.HostID != "" {
			return result.Continue(), false
		}
	}
	p.transition(marklogicv1.DynamicDrainPhaseCancelling, "", "desired replicas no longer require this target; verifying the host before restoring traffic")
	p.next.ResumePhase = ""
	p.event(corev1.EventTypeNormal, drainReasonCancelling, fmt.Sprintf("desired replicas raised to %d; cancelling the scale-in", p.desired))
	return p.beginCancellation(), true
}

// Cancellation or an explicit retry may be the first observation of a
// returning PVC Pod. Verify and record it before it can start terminating.
func (p *drainPass) beginCancellation() result.ReconcileResult {
	if p.next.Target.PodUID == "" && p.findPod(p.next.Target.PodName) != nil {
		return p.cancelling(false)
	}
	return p.persist(time.Second)
}

// External deletion forfeits graceful-drain guarantees, but must not strand the
// bound pod's cleanup finalizer while the StatefulSet waits to replace its ordinal.
func (p *drainPass) checkUnplannedTermination() (result.ReconcileResult, bool) {
	if p.reductionApplied() {
		return result.Continue(), false
	}
	pod := p.findPod(p.next.Target.PodName)
	if pod == nil || pod.DeletionTimestamp == nil {
		return result.Continue(), false
	}
	p.next.TrafficRestoreAuthorized = false
	if p.next.Target.PodUID == "" || string(pod.UID) != p.next.Target.PodUID ||
		p.sts == nil || p.next.Target.StatefulSetUID != string(p.sts.UID) {
		// Never fall through to normal retry discovery for a replacement
		// that is already terminating. It cannot undergo a fresh drain.
		return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonIdentityChanged,
			message: "terminating pod or StatefulSet differs from the bound target"}, marklogicv1.DynamicDrainPhaseRetiringHost), true
	}
	if p.next.UnplannedTermination && p.next.Phase == marklogicv1.DynamicDrainPhaseBlocked &&
		p.next.NextRetryAt != nil && p.now.Before(p.next.NextRetryAt.Time) {
		return p.persist(p.next.NextRetryAt.Sub(p.now)), true
	}
	resume := marklogicv1.DynamicDrainPhaseRetiringHost
	if p.next.Checkpoint != nil && p.next.Checkpoint.AuthorizedAt != nil {
		resume = marklogicv1.DynamicDrainPhaseDeletingPod
	}
	// A conflicting listing at selection can leave only the host ID
	// unbound. A fresh retry may fill that one slot before any irreversible
	// step. Verify the exact member and all live owners before persisting it.
	binding := p.next.Target.HostID == "" && p.mustRemoveMembership() &&
		!p.retirementCommitted() && resume == marklogicv1.DynamicDrainPhaseRetiringHost && p.retryToken() != ""
	if binding {
		if member, found := p.targetMember(); found {
			p.next.Target.HostID = member.HostID
		}
	}
	removed, failure := p.freshActionWithMode(true)
	if binding && p.next.Target.HostID != "" {
		if failure == nil && !removed {
			return p.consumeRetryToken()
		}
		p.next.Target.HostID = ""
		if failure == nil {
			failure = &drainFailure{component: drainComponentMarkLogic, reason: drainReasonIdentityChanged,
				message: "listed host could not be confirmed for the terminating target"}
		}
	}
	if failure != nil {
		return p.block(*failure, resume), true
	}
	if !p.next.UnplannedTermination {
		p.next.UnplannedTermination = true
		p.next.TrafficRestoreAuthorized = false
		p.next.HAProxy = &marklogicv1.DynamicDrainHAProxyStatus{State: marklogicv1.DynamicDrainObservationUnknown,
			Message: "external termination; graceful traffic drain is not guaranteed"}
		p.next.MarkLogic = &marklogicv1.DynamicDrainMarkLogicStatus{State: marklogicv1.DynamicDrainObservationUnknown, HostID: p.next.Target.HostID,
			Message: "external termination; completion of work is not guaranteed"}
		if p.next.Checkpoint == nil {
			p.next.Checkpoint = &marklogicv1.DynamicDrainRetirementRecord{}
		}
		p.next.Checkpoint.DrainVerifiedAt = nil
		p.next.ResumePhase, p.next.NextRetryAt, p.next.LastError = "", nil, nil
		p.transition(resume, drainReasonUnplannedTermination, "external termination detected; performing identity-bound cleanup without a graceful-drain guarantee")
		p.event(corev1.EventTypeWarning, drainReasonUnplannedTermination, p.next.Message)
		return p.persist(time.Second), true
	}
	checkpoint := p.next.Checkpoint
	if checkpoint == nil {
		return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonStatusIncomplete,
			message: "termination cleanup checkpoint is missing"}, resume), true
	}
	if checkpoint.MembershipAction == "" {
		checkpoint.MembershipAction = membershipActionRetain
		if p.mustRemoveMembership() {
			checkpoint.MembershipAction = membershipActionRemove
		}
	}
	if checkpoint.AuthorizedAt != nil {
		return p.deletingPod(false), true
	}
	if checkpoint.MembershipAction == membershipActionRemove && !checkpoint.RemovalRequested {
		checkpoint.RemovalRequested = true
		return p.persist(time.Second), true
	}
	if removed {
		confirmed := metav1.NewTime(p.now)
		checkpoint.MembershipConfirmedAt = &confirmed
	}
	return p.retire(), true
}

func (p *drainPass) pending(recovering bool) result.ReconcileResult {
	pod := p.findPod(p.next.Target.PodName)
	if pod == nil {
		p.next.Message = "waiting for target pod to exist"
		return p.persist(p.poll)
	}
	if p.awaitingRetainedPod() {
		// The retained registration existed before the Pod. Check both
		// identities and persist the first UID before starting the drain.
		if err := p.verifyReadyTarget(p.next.Target.HostID); err != nil {
			return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonStatusIncomplete,
				message: sanitizeDrainError(err)}, marklogicv1.DynamicDrainPhasePending)
		}
		p.recovered(recovering)
		p.next.Message = "retained host bound to its returning pod; verifying before draining"
		return p.persist(time.Second)
	}
	if p.next.Target.PodUID == "" {
		p.next.Target.PodUID = string(pod.UID)
	}
	if member, found := p.targetMember(); found && p.next.Target.HostID == "" {
		p.next.Target.HostID = member.HostID
	}
	if failure := p.checkPVCRetention(); failure != nil {
		return p.block(*failure, marklogicv1.DynamicDrainPhasePending)
	}
	p.recovered(recovering)
	p.transition(marklogicv1.DynamicDrainPhaseDrainingHAProxy, "", "waiting for every HAProxy replica to exclude the target")
	return p.drainingHAProxy(false)
}

func (p *drainPass) checkPVCRetention() *drainFailure {
	if !isDynamicPVCBacked(p.oc.MarklogicGroup) || p.sts == nil {
		return nil
	}
	pod := p.findPod(p.next.Target.PodName)
	if pod == nil {
		return &drainFailure{component: drainComponentKubernetes, reason: drainReasonIdentityChanged, message: "target pod is unavailable"}
	}
	retained, err := p.oc.ensureDynamicRetirementPVCs(p.oc.drainReader(), p.sts, pod)
	if err != nil || !retained {
		message := "waiting for Retain policies and removal of unsafe PVC owner references"
		if err != nil {
			message = sanitizeDrainError(err)
		}
		return &drainFailure{component: drainComponentKubernetes, reason: drainReasonPVCNotRetained,
			message: message}
	}
	return nil
}

func (p *drainPass) observeHAProxyExclusion(requireDrainedWorkers bool) (haproxyDrainObservation, *drainFailure) {
	observation, err := p.oc.observeHAProxyTarget(p.next.Target.PodName, false, requireDrainedWorkers)
	record := &marklogicv1.DynamicDrainHAProxyStatus{
		State: observation.State, ConfigHash: observation.ConfigHash, ServingPods: observation.Serving,
		ConfirmedPods: observation.Confirmed, OldWorkers: observation.OldWorkers, Message: observation.Message,
	}
	if previous := p.next.HAProxy; previous != nil {
		record.LastSuccessfulCheck = previous.LastSuccessfulCheck
	}
	if err != nil {
		record.State, record.Message = marklogicv1.DynamicDrainObservationUnknown, "HAProxy exclusion could not be verified"
		p.next.HAProxy = record
		return observation, &drainFailure{component: drainComponentHAProxy, reason: drainReasonHAProxyVerificationFailed, message: sanitizeDrainError(err)}
	}
	if observation.settled() {
		checked := metav1.NewTime(p.now)
		record.LastSuccessfulCheck = &checked
	}
	p.next.HAProxy = record
	return observation, nil
}

func (p *drainPass) drainingHAProxy(recovering bool) result.ReconcileResult {
	observation, failure := p.observeHAProxyExclusion(true)
	if failure != nil {
		return p.block(*failure, marklogicv1.DynamicDrainPhaseDrainingHAProxy)
	}
	p.recovered(recovering)
	if !observation.settled() {
		p.next.Message = observation.Message
		return p.persist(p.poll)
	}
	message := observation.Message
	if observation.State == marklogicv1.DynamicDrainObservationNotApplicable {
		message = "HAProxy is not applicable: " + observation.Message
	}
	p.event(corev1.EventTypeNormal, drainReasonHAProxyDrained, message)
	p.transition(marklogicv1.DynamicDrainPhaseWaitingForWork, "", "waiting for requests and tasks on the target host to finish")
	return p.waitingForWork(false)
}

func (p *drainPass) waitingForWork(recovering bool) result.ReconcileResult {
	entering := p.prev == nil || p.prev.Phase != marklogicv1.DynamicDrainPhaseWaitingForWork
	haproxy, failure := p.observeHAProxyExclusion(true)
	if failure != nil {
		return p.block(*failure, marklogicv1.DynamicDrainPhaseWaitingForWork)
	}
	if !haproxy.settled() {
		// A new or restarted proxy, or a configuration change, invalidates the exclusion.
		p.transition(marklogicv1.DynamicDrainPhaseDrainingHAProxy, "", haproxy.Message)
		return p.persist(p.poll)
	}
	work, failure := p.observeWork()
	if failure != nil {
		return p.block(*failure, marklogicv1.DynamicDrainPhaseWaitingForWork)
	}
	p.recovered(recovering)
	if entering {
		p.event(corev1.EventTypeNormal, drainReasonWaitingForWork, "waiting for target work: "+describeWork(work))
	}
	if !workIsZero(work) {
		p.next.Message = "waiting for target work: " + describeWork(work)
		return p.persist(p.poll)
	}
	if failure := p.checkPVCRetention(); failure != nil {
		return p.block(*failure, marklogicv1.DynamicDrainPhaseWaitingForWork)
	}
	verified := metav1.NewTime(p.now)
	action := membershipActionRetain
	if p.mustRemoveMembership() {
		action = membershipActionRemove
	}
	if p.next.Checkpoint == nil {
		p.next.Checkpoint = &marklogicv1.DynamicDrainRetirementRecord{}
	}
	p.next.Checkpoint.DrainVerifiedAt, p.next.Checkpoint.MembershipAction = &verified, action
	p.transition(marklogicv1.DynamicDrainPhaseRetiringHost, "", fmt.Sprintf("drain verified; membership action %s is pending", action))
	p.event(corev1.EventTypeNormal, drainReasonReady, fmt.Sprintf("fresh checks show no work on the target and HAProxy %s; membership action %s", strings.ToLower(string(haproxy.State)), action))
	return p.persist(0)
}

func workIsZero(work *marklogicv1.DynamicDrainMarkLogicStatus) bool {
	if work.State == marklogicv1.DynamicDrainObservationNotApplicable {
		return true
	}
	return work.State == marklogicv1.DynamicDrainObservationVerified && work.ActiveRequests != nil && *work.ActiveRequests == 0 &&
		work.QueuedTasks != nil && *work.QueuedTasks == 0 && work.ExecutingTasks != nil && *work.ExecutingTasks == 0
}

func describeWork(work *marklogicv1.DynamicDrainMarkLogicStatus) string {
	if work.State == marklogicv1.DynamicDrainObservationNotApplicable {
		return work.Message
	}
	count := func(value *int64) string {
		if value == nil {
			return "unknown"
		}
		return fmt.Sprint(*value)
	}
	return fmt.Sprintf("%s active requests (including executing tasks), %s executing tasks, %s queued tasks",
		count(work.ActiveRequests), count(work.ExecutingTasks), count(work.QueuedTasks))
}

// observeWork reads fresh, complete work counts for the exact target host.
func (p *drainPass) observeWork() (*marklogicv1.DynamicDrainMarkLogicStatus, *drainFailure) {
	record := &marklogicv1.DynamicDrainMarkLogicStatus{State: marklogicv1.DynamicDrainObservationUnknown, HostID: p.next.Target.HostID}
	if previous := p.next.MarkLogic; previous != nil {
		record.LastSuccessfulCheck = previous.LastSuccessfulCheck
	}
	p.next.MarkLogic = record
	member, found := p.targetMember()
	if p.next.Target.HostID == "" {
		if !found {
			retirement, err := p.retirementAPI()
			if err != nil {
				return record, classifyMarkLogicFailure(err)
			}
			present, err := retirement.HostPresent(p.oc.Ctx, p.groupName, p.next.Target.Hostname, "")
			if err != nil {
				return record, classifyMarkLogicFailure(err)
			}
			if present {
				return record, &drainFailure{component: drainComponentMarkLogic, reason: drainReasonIdentityChanged, message: "target joined without a bound host identity"}
			}
			record.State, record.Message = marklogicv1.DynamicDrainObservationNotApplicable, "target has no registered MarkLogic host; absence verified by name"
			return record, nil
		}
		// The pod joined after the operation started; bind its identity now.
		p.next.Target.HostID, record.HostID = member.HostID, member.HostID
	}
	hostID := p.next.Target.HostID
	online, err := p.client.GetHostOnline(p.oc.Ctx, hostID)
	if err != nil {
		return record, classifyMarkLogicFailure(err)
	}
	if !online {
		return record, &drainFailure{component: drainComponentMarkLogic, reason: drainReasonMarkLogicUnavailable,
			message: "the target host is offline; its work cannot be observed"}
	}
	var observer mlmanage.WorkloadClient = p.client
	if p.oc.WorkloadClientFactory != nil {
		var err error
		observer, err = p.oc.workloadObserver()
		if err != nil {
			return record, classifyMarkLogicFailure(err)
		}
	}
	ctx, cancel := context.WithTimeout(p.oc.Ctx, 30*time.Second)
	defer cancel()
	work, err := observer.ObserveHostWorkload(ctx, p.groupName, p.next.Target.Hostname)
	if err != nil {
		return record, classifyMarkLogicFailure(err)
	}
	if work.HostID != hostID || work.Hostname != p.next.Target.Hostname {
		return record, &drainFailure{component: drainComponentMarkLogic, reason: drainReasonIdentityChanged, message: "workload observation identified another host"}
	}
	active, queued, executing := int64(work.ActiveRequests), int64(work.QueuedTasks), int64(work.ExecutingTasks)
	if active < 0 || queued < 0 || executing < 0 {
		return record, &drainFailure{component: drainComponentMarkLogic, reason: drainReasonStatusIncomplete, message: "work counts are out of range"}
	}
	checked := metav1.NewTime(p.now)
	record.State, record.ActiveRequests, record.QueuedTasks, record.ExecutingTasks = marklogicv1.DynamicDrainObservationVerified, &active, &queued, &executing
	record.LastSuccessfulCheck = &checked
	record.Message = ""
	return record, nil
}

func classifyMarkLogicFailure(err error) *drainFailure {
	message := sanitizeDrainError(err)
	if isPermanentAuthError(err) {
		return &drainFailure{component: drainComponentMarkLogic, reason: drainReasonAuthenticationFailed, message: "MarkLogic denied the status request; check the operator credentials and privileges"}
	}
	lower := strings.ToLower(err.Error())
	for _, marker := range []string{"missing", "invalid", "inconsistent", "incomplete", "unexpected", "results, want", "not the target", "another host"} {
		if strings.Contains(lower, marker) {
			return &drainFailure{component: drainComponentMarkLogic, reason: drainReasonStatusIncomplete, message: message}
		}
	}
	return &drainFailure{component: drainComponentMarkLogic, reason: drainReasonMarkLogicUnavailable, message: message}
}

// sanitizeDrainError keeps a bounded, single-line message. Management API errors may quote
// response bodies, so only the first line is retained.
func sanitizeDrainError(err error) string {
	message := strings.TrimSpace(strings.SplitN(err.Error(), "\n", 2)[0])
	if len(message) > 256 {
		message = message[:256] + "..."
	}
	return message
}

func (p *drainPass) retiringHost(recovering bool) result.ReconcileResult {
	checkpoint := p.next.Checkpoint
	if checkpoint == nil || checkpoint.DrainVerifiedAt == nil {
		p.transition(marklogicv1.DynamicDrainPhaseWaitingForWork, "", "drain evidence is missing; observing work again")
		return p.persist(time.Second)
	}
	removed, failure := p.freshAction()
	if failure != nil {
		return p.actionFailure(failure, marklogicv1.DynamicDrainPhaseRetiringHost)
	}
	if removed {
		confirmed := metav1.NewTime(p.now)
		checkpoint.MembershipConfirmedAt = &confirmed
	}
	if checkpoint.MembershipAction == membershipActionRemove && !checkpoint.RemovalRequested {
		checkpoint.RemovalRequested = true
		return p.persist(time.Second)
	}
	p.recovered(recovering)
	return p.retire()
}

// retire applies and confirms the membership policy, then authorizes exactly one replica reduction.
func (p *drainPass) retire() result.ReconcileResult {
	checkpoint := p.next.Checkpoint
	if checkpoint.MembershipAction == "" {
		checkpoint.MembershipAction = membershipActionRetain
		if p.mustRemoveMembership() {
			checkpoint.MembershipAction = membershipActionRemove
		}
	}
	target := p.next.Target
	if checkpoint.MembershipConfirmedAt == nil {
		if checkpoint.MembershipAction == membershipActionRemove {
			if failure := p.removeMembership(); failure != nil {
				return p.block(*failure, marklogicv1.DynamicDrainPhaseRetiringHost)
			}
			p.hosts = setDynamicHostStatus(p.hosts, target.PodName, target.Hostname, dynamicHostStateRemoved, "host removed from MarkLogic; waiting for pod deletion", target.HostID, 0)
		} else {
			p.hosts = setDynamicHostStatus(p.hosts, target.PodName, target.Hostname, dynamicHostStateRetained, "retaining host membership for pvc-backed scale-in", target.HostID, 0)
		}
		confirmed := metav1.NewTime(p.now)
		checkpoint.MembershipConfirmedAt = &confirmed
		p.event(corev1.EventTypeNormal, drainReasonHostRetired, fmt.Sprintf("membership action %s confirmed", checkpoint.MembershipAction))
	}
	if p.deadlinePassed() && !p.targetTerminating() {
		return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonTimedOut,
			message: "the deadline passed after the host was retired; the replica reduction is not authorized"}, marklogicv1.DynamicDrainPhaseRetiringHost)
	}
	current := statefulSetReplicas(p.sts)
	if target.Ordinal != statefulSetOrdinalStart(p.sts)+current-1 {
		return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonIdentityChanged,
			message: fmt.Sprintf("the StatefulSet has %d replicas, so reducing it would not delete %s", current, target.PodName)}, marklogicv1.DynamicDrainPhaseRetiringHost)
	}
	if p.next.UnplannedTermination {
		p.recovered(p.next.Phase == marklogicv1.DynamicDrainPhaseBlocked)
	}
	authorized := metav1.NewTime(p.now)
	checkpoint.ReplicasFrom, checkpoint.ReplicasTo, checkpoint.AuthorizedAt = current, current-1, &authorized
	reason := ""
	if p.next.UnplannedTermination {
		reason = drainReasonUnplannedTermination
	}
	p.transition(marklogicv1.DynamicDrainPhaseDeletingPod, reason, fmt.Sprintf("replica reduction from %d to %d authorized for %s", current, current-1, target.PodName))
	p.event(corev1.EventTypeNormal, drainReasonPodDeletionAuthorized, fmt.Sprintf("replica reduction from %d to %d authorized", current, current-1))
	return p.persist(0)
}

func (p *drainPass) removeMembership() *drainFailure {
	target := p.next.Target
	retirement, err := p.retirementAPI()
	if err != nil {
		return classifyMarkLogicFailure(err)
	}
	ctx, cancel := context.WithTimeout(p.oc.Ctx, 30*time.Second)
	defer cancel()
	removeErr := retirement.RemoveHost(ctx, target.HostID)
	present, listErr := retirement.HostPresent(ctx, p.groupName, target.Hostname, target.HostID)
	if listErr != nil {
		return &drainFailure{component: drainComponentMarkLogic, reason: drainReasonHostRetirementFailed,
			message: "the membership outcome could not be read: " + sanitizeDrainError(listErr)}
	}
	if present {
		message := "the host is still a member after removal"
		if removeErr != nil && !isNoSuchHostManagementError(removeErr) {
			message = "dynamic host removal failed: " + sanitizeDrainError(removeErr)
		}
		return &drainFailure{component: drainComponentMarkLogic, reason: drainReasonHostRetirementFailed, message: message}
	}
	return nil
}

func (p *drainPass) deletingPod(recovering bool) result.ReconcileResult {
	checkpoint := p.next.Checkpoint
	if checkpoint == nil || checkpoint.AuthorizedAt == nil {
		return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonPodDeletionFailed,
			message: "no replica reduction is authorized"}, marklogicv1.DynamicDrainPhaseRetiringHost)
	}
	current := statefulSetReplicas(p.sts)
	switch {
	case current == checkpoint.ReplicasFrom:
		if _, failure := p.freshActionWithMode(p.next.UnplannedTermination); failure != nil {
			return p.actionFailure(failure, marklogicv1.DynamicDrainPhaseDeletingPod)
		}
		original := p.sts.DeepCopy()
		p.sts.Spec.Replicas = &checkpoint.ReplicasTo
		patch := client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})
		if err := p.oc.Client.Patch(p.oc.Ctx, p.sts, patch); err != nil {
			if apierrors.IsConflict(err) {
				return result.RequeueSoon(1)
			}
			return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonPodDeletionFailed,
				message: "updating StatefulSet replicas failed: " + sanitizeDrainError(err)}, marklogicv1.DynamicDrainPhaseDeletingPod)
		}
		p.next.Message = fmt.Sprintf("StatefulSet reduced to %d replicas; waiting for %s to be deleted", checkpoint.ReplicasTo, p.next.Target.PodName)
		return p.persist(p.poll)
	case current != checkpoint.ReplicasTo:
		return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonPodDeletionFailed,
			message: fmt.Sprintf("StatefulSet has unexpected replica count %d; only %d or %d are permitted", current, checkpoint.ReplicasFrom, checkpoint.ReplicasTo)}, marklogicv1.DynamicDrainPhaseDeletingPod)
	}
	p.recovered(recovering)
	currentGroup := &marklogicv1.MarklogicGroup{}
	currentSTS := &appsv1.StatefulSet{}
	if err := p.oc.drainReader().Get(p.oc.Ctx, client.ObjectKeyFromObject(p.oc.MarklogicGroup), currentGroup); err != nil {
		return result.Error(err)
	}
	if err := p.oc.drainReader().Get(p.oc.Ctx, client.ObjectKeyFromObject(p.sts), currentSTS); err != nil {
		return result.Error(err)
	}
	if string(currentGroup.UID) != p.next.Target.GroupUID || validateDrainRecord(p.prev, dynamicDrainRecord(currentGroup)) != nil ||
		string(currentSTS.UID) != p.next.Target.StatefulSetUID || !metav1.IsControlledBy(currentSTS, currentGroup) ||
		currentSTS.Spec.Replicas == nil || *currentSTS.Spec.Replicas != checkpoint.ReplicasTo {
		return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonIdentityChanged,
			message: "identity or applied reduction changed before finalizer release"}, marklogicv1.DynamicDrainPhaseDeletingPod)
	}
	pod := &corev1.Pod{}
	err := p.oc.drainReader().Get(p.oc.Ctx, client.ObjectKey{Namespace: currentGroup.Namespace, Name: p.next.Target.PodName}, pod)
	if apierrors.IsNotFound(err) {
		pod = nil
	} else if err != nil {
		return result.Error(err)
	} else if string(pod.UID) != p.next.Target.PodUID || !metav1.IsControlledBy(pod, currentSTS) {
		return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonIdentityChanged,
			message: "target identity or ownership changed before finalizer release"}, marklogicv1.DynamicDrainPhaseDeletingPod)
	}
	if pod != nil && string(pod.UID) == p.next.Target.PodUID {
		if err := p.oc.releaseDynamicPodFinalizer(pod); err != nil {
			return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonPodDeletionFailed,
				message: "releasing the pod cleanup finalizer failed: " + sanitizeDrainError(err)}, marklogicv1.DynamicDrainPhaseDeletingPod)
		}
		p.next.Message = fmt.Sprintf("waiting for %s to be deleted", p.next.Target.PodName)
		return p.persist(p.poll)
	}
	if checkpoint.MembershipAction == membershipActionRemove && p.targetStillListed() {
		p.next.Message = "waiting for the removed host to disappear from the membership listing"
		return p.persist(p.poll)
	}
	// After deletion only stale routes matter; earlier workers can no longer reach the pod.
	if !p.next.UnplannedTermination {
		if observation, failure := p.observeHAProxyExclusion(false); failure != nil || !observation.settled() {
			p.next.Message = "waiting for HAProxy to confirm no route to the deleted pod"
			return p.persist(p.poll)
		}
	}
	completed := metav1.NewTime(p.now)
	p.next.CompletedAt = &completed
	p.next.ResumePhase = ""
	message := "pod deletion and route cleanup confirmed"
	reason := p.next.Reason
	if p.next.UnplannedTermination {
		message, reason = "external termination cleanup completed; graceful draining was not guaranteed", drainReasonUnplannedTermination
	}
	p.transition(marklogicv1.DynamicDrainPhaseCompleted, reason, message)
	p.event(corev1.EventTypeNormal, drainReasonCompleted, message)
	return p.persist(time.Second)
}

func (p *drainPass) cancelling(recovering bool) result.ReconcileResult {
	target := p.next.Target
	if p.targetRequired() {
		// Scale-in was requested again; a new operation verifies the target from the start.
		completed := metav1.NewTime(p.now)
		p.next.CompletedAt = &completed
		p.next.TrafficRestoreAuthorized = false
		p.transition(marklogicv1.DynamicDrainPhaseCancelled, "", "scale-in was requested again; a new operation will drain the target")
		p.event(corev1.EventTypeNormal, drainReasonCancelled, "cancellation superseded by a new scale-in request")
		return p.persist(time.Second)
	}
	fail := func(message string) result.ReconcileResult {
		p.next.TrafficRestoreAuthorized = false
		return p.block(drainFailure{component: drainComponentMarkLogic, reason: drainReasonCancellationFailed, message: message}, marklogicv1.DynamicDrainPhaseCancelling)
	}
	member, found, err := verifiedGroupHostForPod(target.PodName, target.Hostname, p.members)
	if err != nil {
		return fail(sanitizeDrainError(err))
	}
	if !p.next.TrafficRestoreAuthorized && target.HostID == "" && !found {
		// The target never joined MarkLogic, so nothing was retired and no route has to be
		// restored. Keeping the operation open would block the join path that admits it.
		retirement, err := p.retirementAPI()
		if err != nil {
			return fail(sanitizeDrainError(err))
		}
		present, err := retirement.HostPresent(p.oc.Ctx, p.groupName, target.Hostname, "")
		if err != nil {
			return fail(sanitizeDrainError(err))
		}
		if !present {
			p.recovered(recovering)
			completed := metav1.NewTime(p.now)
			p.next.CompletedAt = &completed
			p.transition(marklogicv1.DynamicDrainPhaseCancelled, "", "scale-in cancelled before the target joined MarkLogic; the host joins normally")
			p.event(corev1.EventTypeNormal, drainReasonCancelled, "cancelled before the target joined; no compensation was needed")
			return p.persist(time.Second)
		}
	}
	if !found || strings.TrimSpace(member.HostID) == "" || (target.HostID != "" && member.HostID != target.HostID) {
		return fail("target membership is not established or changed; traffic stays excluded")
	}
	if err := p.verifyReadyTarget(member.HostID); err != nil {
		return fail(sanitizeDrainError(err))
	}
	if target.PodUID == "" {
		// Persist the first binding separately. Only a subsequent pass
		// confirming this same UID may lift the routing exclusion.
		p.recovered(recovering)
		p.next.Message = "retained host bound to its returning pod; verifying before restoring traffic"
		return p.persist(time.Second)
	}
	if !p.next.TrafficRestoreAuthorized {
		p.recovered(recovering)
		p.next.TrafficRestoreAuthorized = true
		p.next.Message = "host verified joined and healthy; restoring HAProxy routes"
		return p.persist(time.Second)
	}
	observation, err := p.oc.observeHAProxyTarget(target.PodName, true, false)
	if err != nil {
		return p.block(drainFailure{component: drainComponentHAProxy, reason: drainReasonCancellationFailed, message: sanitizeDrainError(err)}, marklogicv1.DynamicDrainPhaseCancelling)
	}
	p.recovered(recovering)
	if !observation.settled() {
		p.next.Message = observation.Message
		return p.persist(p.poll)
	}
	completed := metav1.NewTime(p.now)
	p.next.CompletedAt = &completed
	p.transition(marklogicv1.DynamicDrainPhaseCancelled, "", "scale-in cancelled; the host is serving again")
	p.event(corev1.EventTypeNormal, drainReasonCancelled, "compensation verified; no deletion is outstanding")
	return p.persist(time.Second)
}

func (p *drainPass) advanceBlocked() result.ReconcileResult {
	resume := p.next.ResumePhase
	if resume == "" {
		resume = marklogicv1.DynamicDrainPhasePending
	}
	if resume != marklogicv1.DynamicDrainPhaseCancelling {
		if step, handled := p.checkCancellation(); handled {
			return step
		}
	}
	if latchedDrainReason(p.next.Reason) {
		// Only the outcome of an already applied reduction is observed; nothing new is started.
		if resume == marklogicv1.DynamicDrainPhaseDeletingPod && p.reductionApplied() && p.next.Reason != drainReasonIdentityChanged {
			return p.runPhase(resume, true)
		}
		return p.persist(drainMaxBackoff)
	}
	if resume != marklogicv1.DynamicDrainPhaseCancelling && !p.reductionApplied() && !p.targetTerminating() && p.deadlinePassed() {
		return p.block(drainFailure{component: drainComponentKubernetes, reason: drainReasonTimedOut,
			message: fmt.Sprintf("drain did not complete within %ds; deletion is not authorized", p.next.TimeoutSeconds)}, resume)
	}
	if p.next.NextRetryAt != nil && p.now.Before(p.next.NextRetryAt.Time) {
		return requeueAfter(p.next.NextRetryAt.Sub(p.now))
	}
	return p.runPhase(resume, true)
}

// recovered leaves Blocked once the interrupted phase made progress again.
func (p *drainPass) recovered(recovering bool) {
	if !recovering || p.next.Phase != marklogicv1.DynamicDrainPhaseBlocked {
		return
	}
	resume := p.next.ResumePhase
	p.next.Phase, p.next.ResumePhase, p.next.Reason = resume, "", ""
	p.next.RetryCount, p.next.NextRetryAt, p.next.LastError = 0, nil, nil
	now := metav1.NewTime(p.now)
	p.next.LastTransitionTime = &now
	p.event(corev1.EventTypeNormal, drainReasonRecovered, fmt.Sprintf("blocker cleared; resuming %s", resume))
}

func (p *drainPass) transition(phase marklogicv1.DynamicDrainPhase, reason, message string) {
	if p.next.Phase != phase || p.next.Reason != reason {
		now := metav1.NewTime(p.now)
		p.next.LastTransitionTime = &now
	}
	p.next.Phase, p.next.Reason, p.next.Message = phase, reason, message
}

// block enters (or stays in) Blocked. Only a changed reason produces a new Warning event.
func (p *drainPass) block(failure drainFailure, resume marklogicv1.DynamicDrainPhase) result.ReconcileResult {
	if p.next.Phase == marklogicv1.DynamicDrainPhaseBlocked && p.next.ResumePhase != "" {
		resume = p.next.ResumePhase
	}
	reasonChanged := p.next.Phase != marklogicv1.DynamicDrainPhaseBlocked || p.next.Reason != failure.reason
	p.transition(marklogicv1.DynamicDrainPhaseBlocked, failure.reason, failure.message)
	p.next.ResumePhase = resume
	occurred := metav1.NewTime(p.now)
	p.next.LastError = &marklogicv1.DynamicDrainError{Component: failure.component, Reason: failure.reason, Message: failure.message, Time: &occurred}
	if reasonChanged {
		p.next.RetryCount = 0
		p.event(corev1.EventTypeWarning, failure.reason, failure.message)
	}
	p.next.RetryCount++
	delay := p.backoff()
	if latchedDrainReason(failure.reason) {
		p.next.NextRetryAt = nil
		delay = drainMaxBackoff
	} else {
		retryAt := metav1.NewTime(p.now.Add(delay))
		p.next.NextRetryAt = &retryAt
	}
	p.oc.ReqLogger.Info("planned dynamic scale-in is blocked", "operation", p.next.OperationID, "pod", p.next.Target.PodName,
		"reason", failure.reason, "message", failure.message, "retry", p.next.RetryCount)
	return p.persist(delay)
}

// backoff is jittered exponential backoff from the poll interval to 30 seconds, capped by the deadline.
func (p *drainPass) backoff() time.Duration {
	delay := p.poll
	for i := int32(1); i < p.next.RetryCount && delay < drainMaxBackoff; i++ {
		delay *= 2
	}
	delay = min(delay, drainMaxBackoff)
	random := make([]byte, 1)
	if _, err := rand.Read(random); err == nil {
		delay += time.Duration(int64(delay) * int64(random[0]) / 1024)
	}
	if p.next.Deadline != nil && p.next.ResumePhase != marklogicv1.DynamicDrainPhaseCancelling {
		if remaining := p.next.Deadline.Sub(p.now); remaining > 0 && remaining < delay {
			delay = remaining
		}
	}
	return max(min(delay, drainMaxBackoff), time.Second)
}

func (p *drainPass) retryToken() string {
	if p.next.Phase != marklogicv1.DynamicDrainPhaseBlocked {
		return ""
	}
	value := strings.TrimSpace(p.oc.MarklogicGroup.Annotations[DynamicDrainRetryAnnotation])
	operationID, token, found := strings.Cut(value, "/")
	if !found || operationID != p.next.OperationID || strings.TrimSpace(token) == "" || value == p.next.LastHandledRetryToken {
		return ""
	}
	return value
}

// consumeRetryToken starts a new attempt for a blocked operation when a fresh token names it.
func (p *drainPass) consumeRetryToken() (result.ReconcileResult, bool) {
	value := p.retryToken()
	if value == "" {
		return result.Continue(), false
	}
	now := metav1.NewTime(p.now)
	deadline := metav1.NewTime(p.now.Add(p.timeout))
	p.next.Attempt++
	p.next.LastHandledRetryToken = value
	p.next.StartedAt, p.next.Deadline, p.next.TimeoutSeconds = &now, &deadline, int32(p.timeout/time.Second)
	p.next.RetryCount, p.next.NextRetryAt, p.next.LastError = 0, nil, nil
	if p.next.Reason == drainReasonIdentityChanged && p.targetRequired() &&
		!p.retirementCommitted() && !p.targetTerminating() && !p.awaitingRetainedPod() {
		p.rediscoverTarget()
	}
	resume := marklogicv1.DynamicDrainPhaseDrainingHAProxy
	switch {
	case p.reductionAuthorized():
		// Recheck the original from/to pair, including a possibly applied
		// patch. Retrying never transfers this permission to another Pod.
		resume = marklogicv1.DynamicDrainPhaseDeletingPod
	case recordedReduction(p.next.Checkpoint):
		// A paused reduction still owns its target, but needs fresh gates
		// before it can be authorized again.
		resume = marklogicv1.DynamicDrainPhaseWaitingForWork
	case p.retirementCommitted():
		// Preserve a confirmed removal or an outstanding removal intent.
		resume = marklogicv1.DynamicDrainPhaseRetiringHost
	default:
		// Drain evidence and authorization from the previous attempt are discarded.
		p.next.Checkpoint = nil
		if p.next.Target.PodUID == "" {
			resume = marklogicv1.DynamicDrainPhasePending
		}
	}
	if p.next.ResumePhase == marklogicv1.DynamicDrainPhaseCancelling && !p.retirementCommitted() {
		resume = marklogicv1.DynamicDrainPhaseCancelling
	}
	p.next.ResumePhase = ""
	p.transition(resume, "", fmt.Sprintf("attempt %d started by explicit retry", p.next.Attempt))
	p.event(corev1.EventTypeNormal, drainReasonRetryRequested, fmt.Sprintf("attempt %d started with deadline %s", p.next.Attempt, deadline.UTC().Format(time.RFC3339)))
	if resume == marklogicv1.DynamicDrainPhaseCancelling {
		return p.beginCancellation(), true
	}
	if resume == marklogicv1.DynamicDrainPhasePending {
		// A retry can be our only observation of the healthy returning
		// Pod before it starts terminating. Do not skip first binding.
		return p.runPhase(resume, false), true
	}
	return p.persist(time.Second), true
}

// rediscoverTarget binds the operation to the current pod, StatefulSet and host for its ordinal.
// Authorization from the old identity is discarded.
func (p *drainPass) rediscoverTarget() {
	target := &p.next.Target
	target.PodUID, target.HostID, target.StatefulSetUID = "", "", ""
	if p.sts != nil {
		target.StatefulSetUID = string(p.sts.UID)
	}
	if pod := p.findPod(target.PodName); pod != nil {
		target.PodUID = string(pod.UID)
	}
	if member, found := p.targetMember(); found {
		target.HostID = member.HostID
	}
	// Authorization is never transferred; consumeRetryToken keeps only irreversible progress.
}

func (p *drainPass) event(eventType, reason, message string) {
	p.events = append(p.events, drainEvent{eventType: eventType, reason: reason, message: message})
}

// persist records the operation before any event is emitted. Events are best effort.
func (p *drainPass) persist(requeue time.Duration) result.ReconcileResult {
	observed := metav1.NewTime(p.now)
	p.next.LastObservationTime = &observed
	message := fmt.Sprintf("planned scale-in of %s: %s", p.next.Target.PodName, p.next.Phase)
	phase := dynamicPhaseReconciling
	if dynamicDrainTerminal(p.next.Phase) {
		message = fmt.Sprintf("planned scale-in of %s %s", p.next.Target.PodName, strings.ToLower(string(p.next.Phase)))
	}
	if err := p.oc.writeDynamicStatus(phase, dynamicReasonScaleIn, message, true, true, true, p.desired, p.localReady, p.ready, p.hosts, p.next); err != nil {
		p.oc.ReqLogger.Error(err, "recording planned dynamic scale-in status failed; no further action is taken", "operation", p.next.OperationID)
		if p.oc.Recorder != nil && !apierrors.IsConflict(err) {
			p.oc.Recorder.Eventf(p.oc.MarklogicGroup, corev1.EventTypeWarning, "DynamicDrainStatusUpdateFailed", "operation %s: status could not be recorded", p.next.OperationID)
		}
		if apierrors.IsConflict(err) {
			return result.RequeueSoon(1)
		}
		return result.Error(err)
	}
	if p.oc.Recorder != nil {
		prefix := fmt.Sprintf("operation %s attempt %d target %s (%s)", p.next.OperationID, p.next.Attempt, p.next.Target.PodName, p.next.Target.PodUID)
		if p.next.Target.HostID != "" {
			prefix += " host " + p.next.Target.HostID
		}
		for _, event := range p.events {
			p.oc.Recorder.Eventf(p.oc.MarklogicGroup, event.eventType, event.reason, "%s: %s", prefix, event.message)
		}
	}
	return requeueAfter(requeue)
}

// upsertDynamicDrainConditions maintains the drain conditions once a drain record exists.
func (oc *OperatorContext) upsertDynamicDrainConditions(drain *marklogicv1.DynamicDrainStatus, now metav1.Time) bool {
	if drain == nil {
		return false
	}
	changed := false
	if drain.OperationID != "" {
		for _, name := range []string{dynamicHAProxyDrainedCondition, dynamicMarkLogicDrainedCondition} {
			if meta.RemoveStatusCondition(&oc.MarklogicGroup.Status.Conditions, name) {
				changed = true
			}
		}
	}
	for _, condition := range dynamicDrainConditions(drain) {
		condition.ObservedGeneration = oc.MarklogicGroup.Generation
		condition.LastTransitionTime = now
		if upsertCondition(&oc.MarklogicGroup.Status.Conditions, condition) {
			changed = true
		}
	}
	return changed
}

func upsertCondition(conditions *[]metav1.Condition, condition metav1.Condition) bool {
	for i := range *conditions {
		existing := &(*conditions)[i]
		if existing.Type != condition.Type {
			continue
		}
		if existing.Status == condition.Status {
			condition.LastTransitionTime = existing.LastTransitionTime
		}
		if *existing == condition {
			return false
		}
		*existing = condition
		return true
	}
	*conditions = append(*conditions, condition)
	return true
}

func dynamicDrainConditions(drain *marklogicv1.DynamicDrainStatus) []metav1.Condition {
	target := drain.Target.PodName
	inProgress := metav1.Condition{Type: DynamicDrainInProgressCondition, Status: metav1.ConditionFalse, Reason: string(drain.Phase),
		Message: fmt.Sprintf("no planned scale-in is active; last operation for %s is %s", target, drain.Phase)}
	if !dynamicDrainTerminal(drain.Phase) {
		inProgress.Status, inProgress.Message = metav1.ConditionTrue, fmt.Sprintf("planned scale-in of %s is %s", target, drain.Phase)
	}
	blocked := metav1.Condition{Type: DynamicDrainBlockedCondition, Status: metav1.ConditionFalse, Reason: "NotBlocked", Message: "no known blocker"}
	if drain.Phase == marklogicv1.DynamicDrainPhaseBlocked {
		blocked.Status, blocked.Reason, blocked.Message = metav1.ConditionTrue, drain.Reason, drainConditionMessage(drain.Message)
	}
	return []metav1.Condition{inProgress, blocked, drainReadyCondition(drain)}
}

func drainReadyCondition(drain *marklogicv1.DynamicDrainStatus) metav1.Condition {
	condition := metav1.Condition{Type: DynamicDrainReadyCondition, Status: metav1.ConditionFalse}
	checkpoint := drain.Checkpoint
	switch {
	case drain.UnplannedTermination:
		condition.Reason, condition.Message = drainReasonUnplannedTermination, "external termination cleanup does not establish a successful graceful drain"
	case drainRetirementCommitted(drain):
		condition.Reason, condition.Message = "RetirementCommitted", "the drain checkpoint was consumed for retirement"
	case drain.Phase == marklogicv1.DynamicDrainPhaseRetiringHost && checkpoint != nil && checkpoint.DrainVerifiedAt != nil:
		condition.Status, condition.Reason, condition.Message = metav1.ConditionTrue, "DrainVerified", "fresh checks show the target excluded from HAProxy and without work"
	case drain.Phase == marklogicv1.DynamicDrainPhaseCancelling || drain.Phase == marklogicv1.DynamicDrainPhaseCancelled:
		condition.Reason, condition.Message = "Cancelled", "the scale-in no longer requires this target"
	case dynamicDrainTerminal(drain.Phase):
		condition.Reason, condition.Message = string(drain.Phase), "no active authorization"
	case drain.HAProxy != nil && drain.HAProxy.State == marklogicv1.DynamicDrainObservationUnknown && drain.Phase != marklogicv1.DynamicDrainPhaseDrainingHAProxy,
		drain.MarkLogic != nil && drain.MarkLogic.State == marklogicv1.DynamicDrainObservationUnknown:
		condition.Status, condition.Reason, condition.Message = metav1.ConditionUnknown, "EvidenceUnavailable", "required drain evidence is unavailable or incomplete"
	case drain.Phase == marklogicv1.DynamicDrainPhaseWaitingForWork:
		condition.Reason, condition.Message = "WorkPending", "work is still running on the target"
	default:
		condition.Reason, condition.Message = "GatesPending", "pre-retirement gates are not yet satisfied"
	}
	return condition
}

func drainConditionMessage(message string) string {
	if strings.TrimSpace(message) == "" {
		return "blocked"
	}
	return message
}

func requeueAfter(delay time.Duration) result.ReconcileResult {
	seconds := int((delay + time.Second - 1) / time.Second)
	return result.RequeueSoon(max(seconds, 1))
}
