// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"reflect"
	"slices"
	"strings"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const pvcRecoveryRecheckSeconds = 30

var errLegacyPVCWriter = errors.New("a legacy cleanup Pod references the data volume")

func dynamicPVCOwnedBy(object, parent metav1.Object, kind schema.GroupVersionKind) bool {
	owner := metav1.GetControllerOf(object)
	return owner != nil && parent.GetUID() != "" && owner.UID == parent.GetUID() &&
		owner.Name == parent.GetName() && owner.Kind == kind.Kind && owner.APIVersion == kind.GroupVersion().String()
}

func pvcRecoveryMessage(name string) string {
	return fmt.Sprintf("Cannot confirm registration of PVC-backed host %s. Automatic cleanup and rejoin are disabled. Preserve the PVC and contact Progress Support.", name)
}

func legacyPVCWriterMessage(name string) string {
	return fmt.Sprintf("A legacy cleanup Pod references the data volume of %s. Preserve the PVC and contact Progress Support.", name)
}

func (oc *OperatorContext) pausePVCRecovery(message string, hosts []marklogicv1.DynamicHostStatus, desired, local, ready int32) result.ReconcileResult {
	if err := oc.setDynamicStatusDetailed(dynamicPhaseDegraded, dynamicReasonClusterRestart, message, true, true, true, desired, local, ready, hosts); err != nil {
		return result.Error(err)
	}
	return result.RequeueSoon(pvcRecoveryRecheckSeconds)
}

// An older controller may have persisted only the pre-dispatch state.
// Neither an empty membership read nor a new Pod proves the volume is fresh.
func pendingPVCInit(host marklogicv1.DynamicHostStatus) bool {
	switch host.State {
	case dynamicHostStateJoining, dynamicHostStateRejoining, dynamicHostStateInitUncertain:
		return true
	}
	return false
}

// A unique member may have no host ID. Even when an earlier failure
// keeps the Pod out of service, its recorded binding is evidence for
// the retained volume. A failed token request alone has no such binding.
func observedPVCMember(host marklogicv1.DynamicHostStatus) bool {
	return isDynamicHostMembershipState(host.State) ||
		(host.State == dynamicHostStateFailed && host.PodUID != "" && host.MemberPodUID == host.PodUID)
}

func requiresPVCRecovery(host marklogicv1.DynamicHostStatus) bool {
	return observedPVCMember(host) || isDynamicRestartRecoveryExpectedHost(host) || pendingPVCInit(host)
}

// Only a canonical StatefulSet ordinal can identify this group's data PVC.
// The ordinal may be outside the desired range during a temporary scale-in.
func dynamicPVCOrdinal(group, name string) bool {
	ordinal := podOrdinal(name)
	return group != "" && ordinal >= 0 && ordinal < math.MaxInt32 && name == fmt.Sprintf("%s-%d", group, ordinal)
}

// A conflicting list cannot establish membership, but observing this exact
// host rules out treating its data as fresh on a subsequent empty read.
func rememberPVCConflict(group *marklogicv1.MarklogicGroup, host *marklogicv1.DynamicHostStatus, name string, members []mlmanage.GroupHost) {
	if !isDynamicPVCBacked(group) || !dynamicPVCOrdinal(group.Spec.Name, name) ||
		pendingPVCInit(*host) || host.PendingInit != nil || host.State == dynamicHostStateRemoving || host.State == dynamicHostStateRemoved {
		return
	}
	fqdn := dynamicPodFQDN(group, name)
	for _, member := range members {
		observed := strings.TrimSuffix(strings.TrimSpace(member.Name), ".")
		if strings.EqualFold(observed, name) || strings.EqualFold(observed, strings.TrimSuffix(fqdn, ".")) {
			host.PodName, host.Hostname = name, fqdn
			host.State, host.Message = dynamicHostStateRejoinPending, pvcRecoveryMessage(name)
			return
		}
	}
}

func retryPVCStatusWrite(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsServiceUnavailable(err) || apierrors.IsTimeout(err)
}

// A writer or member can disappear before the next list. If the writer
// check or status write fails, save only a hold, never the observed identity,
// readiness or any dispatch. Keep the original error for reconciliation.
func (oc *OperatorContext) preserveNewPVCHolds(observed *marklogicv1.MarklogicGroup, hosts []marklogicv1.DynamicHostStatus) error {
	if observed.UID == "" || observed.DeletionTimestamp != nil || !isDynamicPVCBacked(observed) {
		return nil
	}
	var previous []marklogicv1.DynamicHostStatus
	if d := observed.Status.Dynamic; d != nil {
		previous = d.Hosts
	}
	var holds []string
	for _, h := range hosts {
		if h.PendingInit != nil || !dynamicPVCOrdinal(observed.Spec.Name, h.PodName) ||
			(h.State != dynamicHostStateRejoinPending && !observedPVCMember(h)) {
			continue
		}
		old, _ := findDynamicHostStatusByPod(previous, h.PodName)
		if old.PendingInit == nil && !requiresPVCRecovery(old) && (old.State == "" || old.State == dynamicHostStatePending || old.State == dynamicHostStateFailed) {
			holds = append(holds, h.PodName)
		}
	}
	if len(holds) == 0 {
		return nil
	}
	live := &marklogicv1.MarklogicGroup{}
	if err := oc.drainReader().Get(oc.Ctx, client.ObjectKeyFromObject(observed), live); err != nil {
		return err
	}
	if live.UID != observed.UID || live.DeletionTimestamp != nil || live.Generation != observed.Generation ||
		!reflect.DeepEqual(live.Spec, observed.Spec) || !reflect.DeepEqual(live.Status.Dynamic, observed.Status.Dynamic) {
		return nil
	}
	patch := client.MergeFromWithOptions(live.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if live.Status.Dynamic == nil {
		live.Status.Dynamic = &marklogicv1.DynamicGroupStatus{}
	}
	d := live.Status.Dynamic
	for _, name := range holds {
		old, _ := findDynamicHostStatusByPod(d.Hosts, name)
		d.Hosts = setDynamicHostStatus(d.Hosts, name, dynamicPodFQDN(live, name), dynamicHostStateRejoinPending,
			pvcRecoveryMessage(name), old.HostID, old.Attempts)
	}
	return oc.Client.Status().Patch(oc.Ctx, live, patch)
}

// Clear only the dispatch that was conclusively rejected or never sent.
// Token refresh can fail before the next dispatch gets a chance to write
// its own checkpoint.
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
// for and none has a possibly accepted dispatch.
func (oc *OperatorContext) independentPVCJoin(pods, blocked []corev1.Pod, hosts []marklogicv1.DynamicHostStatus, candidates []corev1.Pod, members []mlmanage.GroupHost) (*corev1.Pod, error) {
	previous := oc.MarklogicGroup.Status.Dynamic
	if previous == nil || oc.APIReader == nil || len(blocked) == 0 || len(candidates) == 0 {
		return nil, nil
	}
	fresh := &candidates[0]
	for _, h := range previous.Hosts {
		if h.PendingInit != nil || pendingPVCInit(h) {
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
		} else if h.State == dynamicHostStateRejoinPending {
			// A scaled-in ordinal may have only a retained warning. Active
			// writers and outstanding dispatches were checked above.
			if dynamicPVCOrdinal(oc.MarklogicGroup.Spec.Name, h.PodName) &&
				podOrdinal(h.PodName) >= int(desiredDynamicReplicas(oc.MarklogicGroup)) && findDynamicPodByName(pods, h.PodName) == nil {
				continue
			}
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
	joining, err := oc.livePVCMount(fresh)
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
		}
		retained, err := oc.livePVCMount(pod)
		if err != nil {
			return nil, err
		}
		if retained.StatefulSetUID != joining.StatefulSetUID || claims[retained.ClaimUID] ||
			volumes[retained.VolumeUID] || names[retained.VolumeName] {
			return nil, fmt.Errorf("cannot verify an independent data volume for %s", pod.Name)
		}
		claims[retained.ClaimUID], volumes[retained.VolumeUID], names[retained.VolumeName] = true, true, true
	}
	if _, err := oc.currentDynamicGroup(); err != nil {
		return nil, err
	}
	return fresh, nil
}

// Older releases launched Jobs whose Pods lack the operator's managed-by
// selector. Check their actual data claims without requiring Job permissions.
// Queued Jobs with no Pod must be addressed before upgrading.
func (oc *OperatorContext) legacyPVCWriters() (map[string]bool, error) {
	pods := &corev1.PodList{}
	if err := oc.drainReader().List(oc.Ctx, pods, client.InNamespace(oc.MarklogicGroup.Namespace), client.MatchingLabels{
		"app.kubernetes.io/name":      "marklogic",
		"app.kubernetes.io/instance":  oc.MarklogicGroup.Spec.Name,
		"app.kubernetes.io/component": marklogicComponentDynamicHost,
	}); err != nil {
		return nil, fmt.Errorf("checking legacy PVC cleanup Pods: %w", err)
	}
	claims := make(map[string]bool)
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.Kind != "Job" || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, v := range pod.Spec.Volumes {
			if pvc := v.PersistentVolumeClaim; pvc != nil {
				claims[pvc.ClaimName] = true
			}
		}
	}
	return claims, nil
}

// Do not issue a second init after an unknown response, even across a
// leader change. Never expose a host sharing data with an old cleanup Pod.
func (oc *OperatorContext) checkPVCInitSafety(pods []corev1.Pod, hosts []marklogicv1.DynamicHostStatus, desired, local, ready int32) result.ReconcileResult {
	if !isDynamicPVCBacked(oc.MarklogicGroup) {
		return result.Continue()
	}
	writers, err := oc.legacyPVCWriters()
	if err != nil {
		// The management read already succeeded. Do not lose its evidence
		// just because the separate check for legacy Pods failed.
		if holdErr := oc.preserveNewPVCHolds(oc.MarklogicGroup, hosts); holdErr != nil {
			return result.Error(errors.Join(err, holdErr))
		}
		return result.Error(err)
	}
	// 1.3.1 could drop the row while both the database Pod and membership
	// were absent. Record only a hold, never a Pod owner or a host ID.
	for _, claim := range slices.Sorted(maps.Keys(writers)) {
		name, ok := strings.CutPrefix(claim, dataDirPVCName+"-")
		if !ok || !dynamicPVCOrdinal(oc.MarklogicGroup.Spec.Name, name) {
			continue
		}
		if _, present := findDynamicHostStatusByPod(hosts, name); !present {
			hosts = append(hosts, marklogicv1.DynamicHostStatus{PodName: name, Hostname: dynamicPodFQDN(oc.MarklogicGroup, name)})
		}
	}
	var message string
	for i := range hosts {
		h := &hosts[i]
		// A temporary scale-in cannot clear an outstanding dispatch.
		// Preserve it even while both the Pod and membership are absent.
		if pendingPVCInit(*h) {
			// An overlapping writer can disappear before membership settles.
			// It must not overwrite the evidence of an outstanding init.
			message = "Waiting for membership after init. " + pvcRecoveryMessage(h.PodName)
			h.State = dynamicHostStateInitUncertain
		} else if writers[dataDirPVCName+"-"+h.PodName] {
			if isDynamicHostMembershipState(h.State) && isPodLocallyReady(findDynamicPodByName(pods, h.PodName)) {
				ready--
			}
			h.State = dynamicHostStateRejoinPending
			message = legacyPVCWriterMessage(h.PodName)
		} else {
			continue
		}
		h.Message = message
	}
	if message == "" {
		return result.Continue()
	}
	return oc.pausePVCRecovery(message, hosts, desired, local, ready)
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

type dynamicPVCMount struct {
	StatefulSetUID, ClaimUID, VolumeName, VolumeUID string
}

// Re-read the entire chain after a potentially slow membership check. A
// cached Pod and a conventionally named claim are not proof of ownership.
func (oc *OperatorContext) livePVCMount(pod *corev1.Pod) (*dynamicPVCMount, error) {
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
	if sts.UID == "" || sts.DeletionTimestamp != nil || !dynamicPVCOwnedBy(sts, group, marklogicv1.GroupVersion.WithKind("MarklogicGroup")) ||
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
	if pod.UID == "" || current.UID != pod.UID || !dynamicPVCOwnedBy(current, sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet")) ||
		ReadyDynamicBackendGroup(current) != group.Spec.Name || !net.ParseIP(current.Status.PodIP).IsGlobalUnicast() ||
		!controllerutil.ContainsFinalizer(current, dynamicHostCleanupFinalizer) ||
		!hasDynamicDataMount(&current.Spec, "marklogic-server", claim.Name) {
		return nil, fmt.Errorf("cannot verify the current PVC mount and owner of %s", pod.Name)
	}
	return &dynamicPVCMount{
		StatefulSetUID: string(sts.UID), ClaimUID: string(claim.UID), VolumeName: claim.Spec.VolumeName, VolumeUID: string(volume.UID),
	}, nil
}
