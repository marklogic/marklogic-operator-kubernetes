// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

var errPVCCleanupRequired = errors.New("no cleanup submitted for this recovery")
var errPVCCleanupUnknownHost = errors.New("missing previous host ID, verify retained PVC membership before recovery")
var errPVCCleanupMemberReturned = errors.New("membership returned during PVC recovery")
var errPVCCleanupReadDenied = errors.New("access denied reading PVC cleanup Job")

const pvcRecoveryRecheckSeconds = 30

func pvcCleanupOwnedBy(object, parent metav1.Object, kind schema.GroupVersionKind) bool {
	owner := metav1.GetControllerOf(object)
	return owner != nil && parent.GetUID() != "" && owner.UID == parent.GetUID() &&
		owner.Name == parent.GetName() && owner.Kind == kind.Kind && owner.APIVersion == kind.GroupVersion().String()
}

// A peer can be visible for just one membership read while another ordinal
// is joining. That observation also ends the peer's cleanup authorization,
// even if the final group refresh no longer lists it.
func (oc *OperatorContext) listDynamicJoinMembers(groupClient mlmanage.Client, groupName, target string, hosts []marklogicv1.DynamicHostStatus) ([]mlmanage.GroupHost, error) {
	members, err := groupClient.ListGroupHosts(oc.Ctx, groupName)
	if err != nil || !isDynamicPVCBacked(oc.MarklogicGroup) {
		return members, err
	}
	for i := range hosts {
		h := &hosts[i]
		if h.PodName == target || h.PVCCleanup == nil || h.PVCCleanup.Interrupted {
			continue
		}
		if _, found, _ := verifiedGroupHostForPod(h.PodName, dynamicPodFQDN(oc.MarklogicGroup, h.PodName), members); found {
			h.PVCCleanup = h.PVCCleanup.DeepCopy()
			h.PVCCleanup.Interrupted = true
		}
	}
	return members, nil
}

// A failed result write can leave just the pre-init checkpoint. Job
// collection (or the absence of a Job for a first join) does not resolve it.
func pendingPVCInit(host marklogicv1.DynamicHostStatus) bool {
	if receipt := host.PVCCleanup; receipt != nil {
		return receipt.JobUID != "" && !receipt.Interrupted &&
			(host.State == dynamicHostStateRejoining || host.State == dynamicHostStateInitUncertain)
	}
	return host.PodUID != "" && host.MemberPodUID == host.PodUID &&
		(host.State == dynamicHostStateJoining || host.State == dynamicHostStateInitUncertain)
}

func requiresPVCRecovery(host marklogicv1.DynamicHostStatus) bool {
	return isDynamicRestartRecoveryExpectedHost(host) || pendingPVCInit(host)
}

func retryPVCStatusWrite(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsServiceUnavailable(err) || apierrors.IsTimeout(err)
}

// Clear only the dispatch that was conclusively rejected or never sent.
// Token refresh can fail before the next dispatch gets a chance to write
// its own checkpoint. Keep a verified cleanup receipt for that later try.
func (oc *OperatorContext) clearRejectedPVCInit(pod corev1.Pod, previousOwner string) error {
	group := oc.MarklogicGroup
	sent, ok := recordedDynamicHostForPod(group, pod)
	if !ok || group.UID == "" || group.ResourceVersion == "" || sent.MemberPodUID != string(pod.UID) ||
		!pendingPVCInit(sent) || sent.State == dynamicHostStateInitUncertain {
		return fmt.Errorf("cannot verify the rejected PVC init checkpoint for %s", pod.Name)
	}
	current := group.DeepCopy()
	var firstError error
	var uncertainVersion string
	err := retry.OnError(retry.DefaultRetry, retryPVCStatusWrite, func() error {
		if firstError != nil {
			current = &marklogicv1.MarklogicGroup{}
			if err := oc.drainReader().Get(oc.Ctx, client.ObjectKeyFromObject(group), current); err != nil {
				return err
			}
			// A conflict did not apply. After a lost write response, even
			// an identical row at a different version might be a new attempt.
			if current.UID != group.UID || current.DeletionTimestamp != nil || current.Status.Dynamic == nil ||
				(uncertainVersion != "" && current.ResourceVersion != uncertainVersion) {
				return nil
			}
		}
		for i := range current.Status.Dynamic.Hosts {
			h := &current.Status.Dynamic.Hosts[i]
			if !dynamicHostEquivalentWithoutTimestamp(*h, sent) || !dynamicTimestampEqual(h.LastUpdated, sent.LastUpdated) {
				continue
			}
			original := current.DeepCopy()
			h.MemberPodUID = previousOwner
			h.State = dynamicHostStatePending
			if h.PVCCleanup != nil {
				h.State = dynamicHostStateRejoinPending
			}
			h.Message = "init was not accepted"
			now := metav1.Now()
			h.LastUpdated = &now
			patch := client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})
			err := dynamicCheckpointError(oc.Client.Status().Patch(oc.Ctx, current, patch, client.FieldValidation(metav1.FieldValidationStrict)))
			if firstError == nil {
				firstError = err
			}
			if err != nil && !apierrors.IsConflict(err) {
				uncertainVersion = original.ResourceVersion
			}
			return err
		}
		return nil
	})
	// Do not continue token acquisition against a stale snapshot even
	// if a narrowly scoped corrective write succeeded.
	if firstError != nil {
		return firstError
	}
	if err != nil {
		return err
	}
	*group = *current
	return nil
}

// Only pass a new ordinal when every missing registration is accounted
// for and none can start cleanup or has a possibly accepted dispatch.
func (oc *OperatorContext) independentPVCJoin(pods, blocked []corev1.Pod, previous *marklogicv1.DynamicGroupStatus, hosts []marklogicv1.DynamicHostStatus, candidates []corev1.Pod, members []mlmanage.GroupHost) (*corev1.Pod, error) {
	if previous == nil || oc.APIReader == nil || len(blocked) == 0 || len(candidates) == 0 {
		return nil, nil
	}
	fresh := &candidates[0]
	for _, h := range previous.Hosts {
		if h.PVCCleanup != nil || h.PendingInit != nil || h.State == dynamicHostStateJoining || h.State == dynamicHostStateRejoining || h.State == dynamicHostStateInitUncertain {
			return nil, nil
		}
		if h.PodName == fresh.Name && (h.State != dynamicHostStatePending || h.PodUID != string(fresh.UID) || h.HostID != "" || h.MemberPodUID != "") {
			return nil, nil
		}
	}
	missing := make(map[string]marklogicv1.DynamicHostStatus, len(blocked))
	blocked = slices.Clip(blocked)
	for _, h := range hosts {
		if h.State == dynamicHostStateFailed {
			// An exhausted first join can yield to a sibling. Keep its
			// failure intact and include its volume in the checks below.
			prior, ok := findDynamicHostStatusByPod(previous.Hosts, h.PodName)
			pod := findDynamicPodByName(pods, h.PodName)
			if !ok || pod == nil || !dynamicHostEquivalentWithoutTimestamp(prior, h) ||
				h.Attempts < dynamicJoinRetryBudget || h.HostID != "" || h.MemberPodUID != "" ||
				h.RemovalAttempts != 0 || h.IdentityHistory != nil {
				return nil, nil
			}
			if _, found, err := verifiedGroupHostForPod(h.PodName, dynamicPodFQDN(oc.MarklogicGroup, h.PodName), members); found || err != nil {
				return nil, nil
			}
			blocked = append(blocked, *pod)
			missing[h.PodName] = h
		} else if h.State == dynamicHostStateRejoinPending && h.PVCCleanup == nil {
			missing[h.PodName] = h
		} else if h.State != dynamicHostStatePending && !isDynamicHostMembershipState(h.State) {
			return nil, nil
		}
	}
	if len(missing) != len(blocked) {
		return nil, nil
	}
	next, ok := findDynamicHostStatusByPod(hosts, fresh.Name)
	if !ok || next.State != dynamicHostStatePending || next.HostID != "" || next.MemberPodUID != "" || next.PodUID != string(fresh.UID) {
		return nil, nil
	}
	joining, err := oc.livePVCCleanupTarget(fresh, next)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool)
	for _, member := range members {
		ids[strings.TrimSpace(member.HostID)] = true
	}
	claims := map[string]bool{joining.ClaimUID: true}
	volumes := map[string]bool{joining.VolumeUID: true}
	names := map[string]bool{joining.VolumeName: true}
	for i := range blocked {
		pod := &blocked[i]
		old, ok := missing[pod.Name]
		if !ok || old.PodUID != string(pod.UID) {
			return nil, nil
		}
		if id := strings.TrimSpace(old.HostID); id != "" {
			if ids[id] {
				return nil, nil
			}
			ids[id] = true
			// The first named read already failed. Check the others
			// read-only, without ever triggering a cleanup submission.
			if i > 0 {
				if _, err := defaultDynamicPVCRestartCleanup(oc, pod); !errors.Is(err, errPVCCleanupReadDenied) {
					return nil, nil
				}
			}
		}
		retained, err := oc.livePVCCleanupTarget(pod, old)
		if err != nil {
			return nil, err
		}
		if retained.StatefulSetUID != joining.StatefulSetUID || claims[retained.ClaimUID] ||
			volumes[retained.VolumeUID] || names[retained.VolumeName] {
			return nil, fmt.Errorf("cannot verify an independent data volume for %s", pod.Name)
		}
		claims[retained.ClaimUID], volumes[retained.VolumeUID], names[retained.VolumeName] = true, true, true
	}
	return fresh, nil
}

// Even a single confirmed reappearance ends this recovery. A later empty
// read must not resurrect the completed Job or the token just obtained.
func (oc *OperatorContext) discardPVCCleanup(name string, hosts []marklogicv1.DynamicHostStatus, desired, local, ready int32, cause error) result.ReconcileResult {
	message := errPVCCleanupMemberReturned.Error()
	phase := dynamicPhaseReconciling
	if !errors.Is(cause, errPVCCleanupMemberReturned) {
		phase = dynamicPhaseDegraded
		message = fmt.Sprintf("could not reconfirm membership for %s after init: %v", name, cause)
	}
	for i := range hosts {
		if hosts[i].PodName == name {
			hosts[i].PVCCleanup = nil
			hosts[i].State = dynamicHostStateRejoinPending
			hosts[i].Message = message
			hosts[i].Attempts = 0
		}
	}
	if err := oc.setDynamicStatusDetailed(phase, dynamicReasonClusterRestart, message,
		true, true, true, desired, local, ready, hosts); err != nil {
		return result.Error(err)
	}
	return result.RequeueSoon(dynamicJoinRequeueSeconds)
}

// Returning membership can be observed before another Pod's preparation
// fails or a status write is lost. Persist only the revocations, never the
// stale group status or an action. The caller must still see the failure.
func (oc *OperatorContext) preservePVCCleanupRevocations(before *marklogicv1.MarklogicGroup, next []marklogicv1.DynamicHostStatus, cause error) error {
	if before.UID == "" || before.Status.Dynamic == nil || oc.APIReader == nil || !isDynamicPVCBacked(before) {
		return cause
	}
	var revoked []marklogicv1.DynamicHostStatus
	for _, old := range before.Status.Dynamic.Hosts {
		if old.PVCCleanup == nil || old.PVCCleanup.JobUID == "" || old.PVCCleanup.Interrupted {
			continue
		}
		if h, ok := findDynamicHostStatusByPod(next, old.PodName); ok && (h.PVCCleanup == nil || h.PVCCleanup.Interrupted) {
			revoked = append(revoked, old)
		}
	}
	if len(revoked) == 0 {
		return cause
	}
	err := retry.OnError(retry.DefaultRetry, retryPVCStatusWrite, func() error {
		current := &marklogicv1.MarklogicGroup{}
		if err := oc.APIReader.Get(oc.Ctx, client.ObjectKeyFromObject(before), current); err != nil {
			return err
		}
		if current.UID != before.UID || current.DeletionTimestamp != nil || current.Status.Dynamic == nil {
			return nil
		}
		original := current.DeepCopy()
		changed := false
		for i := range current.Status.Dynamic.Hosts {
			h := &current.Status.Dynamic.Hosts[i]
			old, ok := findDynamicHostStatusByPod(revoked, h.PodName)
			if ok && h.State == old.State && h.PodUID == old.PodUID && h.MemberPodUID == old.MemberPodUID &&
				h.HostID == old.HostID && h.PVCCleanup != nil && *h.PVCCleanup == *old.PVCCleanup {
				h.PVCCleanup.Interrupted = true
				changed = true
			}
		}
		if !changed {
			return nil
		}
		patch := client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})
		return dynamicCheckpointError(oc.Client.Status().Patch(oc.Ctx, current, patch, client.FieldValidation(metav1.FieldValidationStrict)))
	})
	if err != nil {
		return errors.Join(cause, fmt.Errorf("could not revoke prior PVC cleanup: %w", err))
	}
	return cause
}

// A pending Job can outlive the observation that justified it. Keep its
// target out of service, but preserve fresh membership for all other Pods.
func (oc *OperatorContext) checkInterruptedPVCCleanup(pods []corev1.Pod, members []mlmanage.GroupHost, previous, next []marklogicv1.DynamicHostStatus, desired, local, ready int32) result.ReconcileResult {
	if !isDynamicPVCBacked(oc.MarklogicGroup) {
		return result.Continue()
	}
	var message string
	for _, host := range previous {
		pending := pendingPVCInit(host)
		if host.PVCCleanup == nil && !pending {
			continue
		}
		i := slices.IndexFunc(next, func(h marklogicv1.DynamicHostStatus) bool { return h.PodName == host.PodName })
		if i < 0 {
			continue
		}
		pod := findDynamicPodByName(pods, host.PodName)
		_, found, err := verifiedGroupHostForPod(host.PodName, dynamicPodFQDN(oc.MarklogicGroup, host.PodName), members)
		if pending {
			if !found {
				next[i] = *host.DeepCopy()
				next[i].State = dynamicHostStateInitUncertain
				message = fmt.Sprintf("awaiting membership after PVC init for %s. Verify the retained volume before intervention", host.PodName)
				next[i].Message = message
			}
			continue
		}
		// Absent peers are already excluded from routing. Let the normal
		// recovery pass check their Job without blocking the other ordinals.
		if !found && err == nil && pod != nil && string(pod.UID) == host.PodUID {
			continue
		}
		original := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: host.PodName, UID: types.UID(host.PodUID)}}
		complete, checkErr := defaultDynamicPVCRestartCleanup(oc, original)
		if complete && !host.PVCCleanup.Interrupted {
			continue
		}
		if found && isPodLocallyReady(pod) && !isDynamicPodStartupTimeoutFailure(next[i]) {
			ready--
		}
		next[i] = *host.DeepCopy()
		next[i].State = dynamicHostStateRejoinPending
		next[i].PVCCleanup.Interrupted = true
		message = fmt.Sprintf("waiting for interrupted PVC cleanup of %s to finish", host.PodName)
		if complete {
			next[i].PVCCleanup = nil
			message = fmt.Sprintf("discarding interrupted PVC cleanup result for %s", host.PodName)
		} else if checkErr != nil {
			message = fmt.Sprintf("cannot verify interrupted PVC cleanup of %s: %v", host.PodName, checkErr)
		}
		next[i].Message = message
	}
	if message == "" {
		return result.Continue()
	}
	if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonClusterRestart, message, true, true, true, desired, local, ready, next); err != nil {
		return result.Error(err)
	}
	return result.RequeueSoon(dynamicJoinRequeueSeconds)
}

func (oc *OperatorContext) reconcilePVCCleanup(groupClient mlmanage.Client, groupName string, pod *corev1.Pod, hosts []marklogicv1.DynamicHostStatus, persist func() error) (bool, error) {
	for i := range hosts {
		host := &hosts[i]
		if host.PodName != pod.Name {
			continue
		}
		if strings.TrimSpace(host.HostID) == "" {
			return false, errPVCCleanupUnknownHost
		}
		cleaned, err := DynamicPVCRestartCleanup(oc, pod)
		if errors.Is(err, errPVCCleanupRequired) && host.PVCCleanup == nil {
			return false, oc.submitPVCCleanup(groupClient, groupName, pod, hosts, i, persist)
		}
		if cleaned && host.PVCCleanup != nil {
			if host.PVCCleanup.Interrupted {
				return false, errPVCCleanupMemberReturned
			}
			if err := oc.verifyPVCCleanup(groupClient, groupName, pod, hosts); err != nil {
				return false, err
			}
		}
		return cleaned, err
	}
	return false, fmt.Errorf("missing recovery status for %s", pod.Name)
}

// Keep the fixed Job name as a lock across recoveries and upgrades. The UID
// from our Create, never the name, identifies the work for this membership loss.
func defaultDynamicPVCRestartCleanup(oc *OperatorContext, pod *corev1.Pod) (bool, error) {
	if oc == nil || oc.MarklogicGroup == nil || pod == nil || oc.APIReader == nil {
		return false, fmt.Errorf("PVC restart cleanup requires a group, a Pod and an uncached API reader")
	}
	group := oc.MarklogicGroup
	host, _ := recordedDynamicHostForPod(group, *pod)
	binding := host.PVCCleanup
	job := &batchv1.Job{}
	key := client.ObjectKey{Namespace: group.Namespace, Name: dynamicPVCRestartCleanupJobName(group.Spec.Name, pod.Name)}
	// The manager's cached client would start a Job informer and wait for
	// list/watch permission even for this single, named read.
	err := oc.APIReader.Get(oc.Ctx, key, job)
	if apierrors.IsNotFound(err) {
		if binding != nil {
			return false, fmt.Errorf("cannot verify previously submitted PVC cleanup for %s", pod.Name)
		}
		return false, errPVCCleanupRequired
	}
	if err != nil {
		if apierrors.IsForbidden(err) && binding == nil {
			return false, fmt.Errorf("%w %s: %w", errPVCCleanupReadDenied, key.Name, err)
		}
		return false, fmt.Errorf("reading PVC cleanup Job %s: %w", key.Name, err)
	}
	if !pvcCleanupOwnedBy(job, group, marklogicv1.GroupVersion.WithKind("MarklogicGroup")) || job.UID == "" || len(job.OwnerReferences) != 1 {
		return false, fmt.Errorf("unverified owner or UID of PVC cleanup Job %s", key.Name)
	}
	if binding == nil {
		// A completed Job may remain for its entire TTL after a successful
		// rejoin. Wait for collection without adopting or deleting it.
		return false, nil
	}
	if binding.JobUID == "" || string(job.UID) != binding.JobUID || job.DeletionTimestamp != nil {
		return false, fmt.Errorf("cannot verify the current PVC cleanup Job %s", key.Name)
	}
	expected := dynamicPVCCleanupJob(group, host)
	for key, value := range expected.Spec.Template.Annotations {
		if job.Spec.Template.Annotations[key] != value {
			return false, fmt.Errorf("PVC cleanup destination changed for %s", pod.Name)
		}
	}
	spec := &job.Spec.Template.Spec
	if len(spec.Containers) != 1 || len(spec.InitContainers) != 0 || len(spec.Volumes) != 1 ||
		!hasDynamicDataMount(spec, "cleanup", dataDirPVCName+"-"+pod.Name) ||
		spec.Containers[0].Image != group.Spec.Image || len(spec.Containers[0].Args) != 0 ||
		!slices.Equal(spec.Containers[0].Command, expected.Spec.Template.Spec.Containers[0].Command) {
		return false, fmt.Errorf("unexpected PVC cleanup template for %s", pod.Name)
	}
	complete := false
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobFailed, batchv1.JobFailureTarget:
			return false, fmt.Errorf("PVC cleanup Job %s failed", job.Name)
		case batchv1.JobComplete:
			complete = true
		}
	}
	if job.Status.Failed > 0 {
		return false, fmt.Errorf("PVC cleanup Job %s failed", job.Name)
	}
	return complete && job.Status.Succeeded == 1 && job.Status.Active == 0 &&
		(job.Status.Terminating == nil || *job.Status.Terminating == 0), nil
}

func hasDynamicDataMount(spec *corev1.PodSpec, container, claim string) bool {
	volume := findVolume(spec.Volumes, dataDirPVCName)
	if volume < 0 {
		return false
	}
	source := spec.Volumes[volume].PersistentVolumeClaim
	if source == nil || source.ClaimName != claim || source.ReadOnly {
		return false
	}
	for _, c := range spec.Containers {
		if c.Name == container {
			for _, mount := range c.VolumeMounts {
				if mount.Name == dataDirPVCName && mount.MountPath == "/var/opt/MarkLogic" &&
					mount.SubPath == "" && mount.SubPathExpr == "" && !mount.ReadOnly {
					return true
				}
			}
		}
	}
	return false
}

// Re-read the entire chain after a potentially slow membership check. A
// cached Pod and a conventionally named claim are not proof of ownership.
func (oc *OperatorContext) livePVCCleanupTarget(pod *corev1.Pod, host marklogicv1.DynamicHostStatus) (*marklogicv1.DynamicHostPVCCleanup, error) {
	group := oc.MarklogicGroup
	ordinal := podOrdinal(pod.Name)
	if group.UID == "" || group.DeletionTimestamp != nil || !group.Spec.IsDynamic || !isDynamicPVCBacked(group) ||
		ordinal < 0 || ordinal >= int(desiredDynamicReplicas(group)) || pod.Namespace != group.Namespace ||
		pod.Name != fmt.Sprintf("%s-%d", group.Spec.Name, ordinal) || group.Spec.Image == "" ||
		storageOperation(group) != nil || isResizeOperationActive(group.Status.VolumeResizeStatus) {
		return nil, fmt.Errorf("invalid or changing PVC recovery target %s", pod.Name)
	}
	if d := dynamicDrainRecord(group); d != nil && !dynamicDrainTerminal(d.Phase) {
		return nil, fmt.Errorf("drain in progress for %s", group.Name)
	}
	sts := &appsv1.StatefulSet{}
	if err := oc.APIReader.Get(oc.Ctx, client.ObjectKey{Namespace: group.Namespace, Name: group.Spec.Name}, sts); err != nil {
		return nil, err
	}
	if sts.UID == "" || sts.DeletionTimestamp != nil || !pvcCleanupOwnedBy(sts, group, marklogicv1.GroupVersion.WithKind("MarklogicGroup")) ||
		sts.Spec.Replicas == nil || statefulSetOrdinalStart(sts) != 0 || ordinal >= int(*sts.Spec.Replicas) ||
		!slices.ContainsFunc(sts.Spec.VolumeClaimTemplates, func(c corev1.PersistentVolumeClaim) bool { return c.Name == dataDirPVCName }) {
		return nil, fmt.Errorf("cannot verify the StatefulSet for %s", pod.Name)
	}
	claim := &corev1.PersistentVolumeClaim{}
	if err := oc.APIReader.Get(oc.Ctx, client.ObjectKey{Namespace: group.Namespace, Name: dataDirPVCName + "-" + pod.Name}, claim); err != nil {
		return nil, err
	}
	if claim.UID == "" || claim.DeletionTimestamp != nil || claim.Status.Phase != corev1.ClaimBound || claim.Spec.VolumeName == "" ||
		(claim.Spec.VolumeMode != nil && *claim.Spec.VolumeMode != corev1.PersistentVolumeFilesystem) {
		return nil, fmt.Errorf("cannot verify a bound filesystem PVC for %s", pod.Name)
	}
	if err := oc.verifyVolumeAttributesClassClaim(group, sts, dataDirPVCName, int64(ordinal), claim); err != nil {
		return nil, err
	}
	if len(claim.OwnerReferences) == 0 && claim.Annotations[dataPVCGroupUIDAnnotation] == "" {
		// StatefulSet retention normally leaves no owner reference. Require
		// the controller's template labels as well as the live Pod mount.
		for key, value := range getSelectorLabelsByComponent(group.Spec.Name, true) {
			if claim.Labels[key] != value {
				return nil, fmt.Errorf("unverified retained PVC %s", claim.Name)
			}
		}
	}
	volume := &corev1.PersistentVolume{}
	if err := oc.APIReader.Get(oc.Ctx, client.ObjectKey{Name: claim.Spec.VolumeName}, volume); err != nil {
		return nil, err
	}
	ref := volume.Spec.ClaimRef
	if volume.UID == "" || volume.DeletionTimestamp != nil || volume.Status.Phase != corev1.VolumeBound ||
		ref == nil || ref.UID != claim.UID || ref.Name != claim.Name || ref.Namespace != claim.Namespace ||
		(volume.Spec.VolumeMode != nil && *volume.Spec.VolumeMode != corev1.PersistentVolumeFilesystem) {
		return nil, fmt.Errorf("cannot verify the backing volume of %s", claim.Name)
	}
	current := &corev1.Pod{}
	if err := oc.APIReader.Get(oc.Ctx, client.ObjectKeyFromObject(pod), current); err != nil {
		return nil, err
	}
	if pod.UID == "" || current.UID != pod.UID || !pvcCleanupOwnedBy(current, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) ||
		ReadyDynamicBackendGroup(current) != group.Spec.Name || !net.ParseIP(current.Status.PodIP).IsGlobalUnicast() ||
		!controllerutil.ContainsFinalizer(current, dynamicHostCleanupFinalizer) ||
		!hasDynamicDataMount(&current.Spec, "marklogic-server", claim.Name) {
		return nil, fmt.Errorf("cannot verify the current PVC mount and owner of %s", pod.Name)
	}
	live, err := oc.currentDynamicGroup()
	if err != nil {
		return nil, err
	}
	// A successful PATCH alone is not proof that the CRD retained the
	// checkpoint. Verify it on an independent, uncached read.
	if host.PVCCleanup != nil {
		stored, ok := recordedDynamicHostForPod(live, *current)
		if !ok || stored.HostID != host.HostID || stored.PVCCleanup == nil || *stored.PVCCleanup != *host.PVCCleanup ||
			(stored.State != dynamicHostStateRejoinPending && stored.State != dynamicHostStateRejoining) {
			return nil, fmt.Errorf("missing or inconsistent PVC recovery checkpoint for %s", pod.Name)
		}
	}
	return &marklogicv1.DynamicHostPVCCleanup{
		StatefulSetUID: string(sts.UID), ClaimUID: string(claim.UID), VolumeName: claim.Spec.VolumeName, VolumeUID: string(volume.UID),
	}, nil
}

func (oc *OperatorContext) verifyPVCCleanup(groupClient mlmanage.Client, groupName string, pod *corev1.Pod, hosts []marklogicv1.DynamicHostStatus) error {
	host, ok := findDynamicHostStatusByPod(hosts, pod.Name)
	if !ok || host.PVCCleanup == nil || host.PVCCleanup.Interrupted || strings.TrimSpace(host.HostID) == "" ||
		groupName != resolvedMarkLogicGroupName(oc.MarklogicGroup) {
		return fmt.Errorf("missing or inconsistent PVC recovery checkpoint for %s", pod.Name)
	}
	members, err := oc.listDynamicJoinMembers(groupClient, groupName, pod.Name, hosts)
	if err != nil {
		return fmt.Errorf("checking membership before PVC recovery: %w", err)
	}
	if _, found, err := verifiedGroupHostForPod(pod.Name, dynamicPodFQDN(oc.MarklogicGroup, pod.Name), members); err != nil {
		return err
	} else if found {
		return errPVCCleanupMemberReturned
	}
	for _, member := range members {
		if strings.TrimSpace(member.Name) == "" || strings.TrimSpace(member.HostID) == strings.TrimSpace(host.HostID) {
			return fmt.Errorf("ambiguous membership for %s", pod.Name)
		}
	}
	if host.PVCCleanup.JobUID != "" {
		complete, err := defaultDynamicPVCRestartCleanup(oc, pod)
		if err != nil {
			return err
		}
		if !complete {
			return fmt.Errorf("PVC cleanup completion changed for %s", pod.Name)
		}
	}
	target, err := oc.livePVCCleanupTarget(pod, host)
	if err != nil {
		return err
	}
	target.JobUID = host.PVCCleanup.JobUID
	if *target != *host.PVCCleanup {
		return fmt.Errorf("PVC recovery target for %s changed", pod.Name)
	}
	return nil
}

// Record intent before Create. A lost response, a failed UID checkpoint or
// a Job removed before we observed completion cannot authorize another wipe.
func (oc *OperatorContext) submitPVCCleanup(groupClient mlmanage.Client, groupName string, pod *corev1.Pod, hosts []marklogicv1.DynamicHostStatus, index int, persist func() error) error {
	host := &hosts[index]
	target, err := oc.livePVCCleanupTarget(pod, *host)
	if err != nil {
		return err
	}
	group := oc.MarklogicGroup
	job := dynamicPVCCleanupJob(group, *host)
	if err := controllerutil.SetControllerReference(group, job, oc.Scheme); err != nil {
		return err
	}
	host.PVCCleanup = target
	if err := persist(); err != nil {
		return &dynamicInitPreparationError{err}
	}
	if err := oc.verifyPVCCleanup(groupClient, groupName, pod, hosts); err != nil {
		host.PVCCleanup = nil // No submission was attempted.
		return err
	}
	if err := oc.Client.Create(oc.Ctx, job); err != nil {
		if apierrors.IsForbidden(err) || apierrors.IsAlreadyExists(err) {
			host.PVCCleanup = nil // The API explicitly rejected our create.
		}
		return fmt.Errorf("creating PVC cleanup Job for %s: %w", pod.Name, err)
	}
	if job.UID == "" {
		return fmt.Errorf("missing UID in PVC cleanup Job response for %s", pod.Name)
	}
	host.PVCCleanup = target.DeepCopy()
	host.PVCCleanup.JobUID = string(job.UID)
	return nil
}

func dynamicPVCCleanupJob(group *marklogicv1.MarklogicGroup, host marklogicv1.DynamicHostStatus) *batchv1.Job {
	jobName := dynamicPVCRestartCleanupJobName(group.Spec.Name, host.PodName)
	claimName := dataDirPVCName + "-" + host.PodName
	backoffLimit := int32(0)
	ttlSeconds := int32(300)
	cleanupCommand := "set -euo pipefail; find /var/opt/MarkLogic -mindepth 1 -maxdepth 1 ! -name Logs -exec rm -rf {} +"
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: group.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":      "marklogic",
				"app.kubernetes.io/instance":  group.Spec.Name,
				"app.kubernetes.io/component": "dynamic-host",
				"marklogic.progress.com/task": "dynamic-restart-recovery-cleanup",
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoffLimit,
			TTLSecondsAfterFinished: &ttlSeconds,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					// Pin the effective management target across reconciles.
					// Unrelated metadata or replica changes need no new Job.
					Annotations: map[string]string{
						"marklogic.progress.com/cleanup-bootstrap": group.Spec.BootstrapHost,
						"marklogic.progress.com/cleanup-group":     resolvedMarkLogicGroupName(group),
						"marklogic.progress.com/cleanup-host":      dynamicPodFQDN(group, host.PodName),
						"marklogic.progress.com/cleanup-pod-uid":   host.PodUID,
						"marklogic.progress.com/cleanup-host-id":   host.HostID,
					},
					Labels: map[string]string{
						"app.kubernetes.io/name":      "marklogic",
						"app.kubernetes.io/instance":  group.Spec.Name,
						"app.kubernetes.io/component": "dynamic-host",
					},
				},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Tolerations:   group.Spec.Tolerations,
					Containers: []corev1.Container{{
						Name:    "cleanup",
						Image:   group.Spec.Image,
						Command: []string{"/bin/bash", "-c", cleanupCommand},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "datadir",
							MountPath: "/var/opt/MarkLogic",
						}},
					}},
					Volumes: []corev1.Volume{{
						Name:         "datadir",
						VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claimName}},
					}},
				},
			},
		},
	}
}
