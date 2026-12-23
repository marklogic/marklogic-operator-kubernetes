// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"fmt"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	dynamicDrainPrepared     = "Prepared"
	dynamicDrainRemovingHost = "RemovingHost"
	dynamicDrainDeletingPod  = "DeletingPod"
)

func generateDynamicDrainHAProxyData(ctx context.Context, reader client.Reader, cluster *marklogicv1.MarklogicCluster) (map[string]string, bool, error) {
	effective := cluster.DeepCopy()
	committed := false
	excluded := map[string]map[int]bool{}
	for _, entry := range effective.Spec.MarkLogicGroups {
		if entry == nil {
			continue
		}
		group := &marklogicv1.MarklogicGroup{}
		if err := reader.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: entry.Name}, group); err != nil {
			if apierrors.IsNotFound(err) && !dynamicAutoscalingEnabled(entry.Dynamic) {
				if entry.IsDynamic {
					entry.Replicas = new(int32)
				}
				continue
			}
			return nil, false, fmt.Errorf("reading group %s retirement exclusion: %w", entry.Name, err)
		}
		if dynamicAutoscalingEnabled(entry.Dynamic) {
			replicas, err := dynamicGroupReplicaIntent(cluster, entry, group)
			if err != nil {
				return nil, false, fmt.Errorf("resolving group %s autoscaled routing: %w", entry.Name, err)
			}
			entry.Replicas = &replicas
		}
		if entry.IsDynamic {
			if !group.Spec.IsDynamic || !metav1.IsControlledBy(group, cluster) || group.Spec.Name != entry.Name || entry.Replicas == nil {
				return nil, false, fmt.Errorf("group %s dynamic routing identity or replicas cannot be verified", entry.Name)
			}
			if serves, _ := haproxyServesGroup(cluster, entry.Name); serves {
				blocked, err := unjoinedDynamicBackends(ctx, reader, group, *entry.Replicas)
				if err != nil {
					return nil, false, err
				}
				excluded[entry.Name] = blocked
			}
		}
		if group.Status.Dynamic == nil || group.Status.Dynamic.Drain == nil {
			continue
		}
		d := group.Status.Dynamic.Drain
		if !metav1.IsControlledBy(group, cluster) {
			return nil, false, fmt.Errorf("group %s retirement ownership cannot be verified", entry.Name)
		}
		if ordinal, found := DynamicDrainExcludedOrdinal(group); found {
			if excluded[entry.Name] == nil {
				excluded[entry.Name] = map[int]bool{}
			}
			excluded[entry.Name][int(ordinal)] = true
			committed = true
		}
		if !legacyDynamicDrain(d) {
			if d.Target.ClusterUID != "" && d.Target.ClusterUID != string(cluster.UID) {
				return nil, false, fmt.Errorf("group %s retirement belongs to another cluster", entry.Name)
			}
			continue
		}
		if d.Phase == dynamicDrainPrepared {
			continue
		}
		if d.ClusterUID != cluster.UID || d.FromReplicas < 1 ||
			(d.Phase != dynamicDrainRemovingHost && d.Phase != dynamicDrainDeletingPod) {
			return nil, false, fmt.Errorf("group %s has an unverifiable committed retirement exclusion", entry.Name)
		}
		committed = true
		limit := d.FromReplicas - 1
		if entry.Replicas == nil || *entry.Replicas > limit {
			entry.Replicas = &limit
		}
	}
	return generateHAProxyConfigMapDataExcluding(ctx, effective, excluded), committed, nil
}

func routableDynamicMember(host marklogicv1.DynamicHostStatus) bool {
	if host.PodUID == "" || host.PodUID != host.MemberPodUID || host.PendingInit != nil || identityHistoryFull(host) {
		return false
	}
	switch host.State {
	case dynamicHostStateJoined, dynamicHostStateRejoined, dynamicHostStateRetained:
		return true
	}
	return false
}

// ReadyDynamicBackendGroup identifies a potential routing change for the
// cluster watch. Membership and recorded UID are checked when rendering.
func ReadyDynamicBackendGroup(pod *corev1.Pod) string {
	if pod == nil || pod.Labels["app.kubernetes.io/component"] != marklogicComponentDynamicHost ||
		pod.UID == "" || pod.DeletionTimestamp != nil || !isPodLocallyReady(pod) {
		return ""
	}
	group := pod.Labels["app.kubernetes.io/instance"]
	if group == "" || pod.Name != fmt.Sprintf("%s-%d", group, podOrdinal(pod.Name)) {
		return ""
	}
	for key, value := range getSelectorLabelsByComponent(group, true) {
		if pod.Labels[key] != value {
			return ""
		}
	}
	return group
}

// Headless DNS publishes unready Pods. Require both a joined member and a
// live, ready Pod with the same UID before adding the ordinal to either frontend.
func unjoinedDynamicBackends(ctx context.Context, reader client.Reader, group *marklogicv1.MarklogicGroup, replicas int32) (map[int]bool, error) {
	blocked := map[int]bool{}
	for ordinal := 0; ordinal < int(replicas); ordinal++ {
		blocked[ordinal] = true
	}
	if group.Status.Dynamic == nil || group.DeletionTimestamp != nil || replicas == 0 {
		return blocked, nil
	}
	members := map[string]string{}
	for _, host := range group.Status.Dynamic.Hosts {
		if routableDynamicMember(host) {
			members[host.PodName] = host.PodUID
		}
	}
	if len(members) == 0 {
		return blocked, nil
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(group.Namespace), client.MatchingLabels(getSelectorLabelsByComponent(group.Name, true))); err != nil {
		return nil, fmt.Errorf("checking dynamic backend Pods for %s: %w", group.Name, err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		ordinal := podOrdinal(pod.Name)
		if members[pod.Name] == string(pod.UID) && ReadyDynamicBackendGroup(pod) == group.Name {
			delete(blocked, int(ordinal))
		}
	}
	return blocked, nil
}

func (oc *OperatorContext) retirementClient() (mlmanage.HostRetirementClient, error) {
	user, password, err := oc.readCredentialSecret(oc.MarklogicGroup.Spec.SecretName)
	if err != nil {
		return nil, err
	}
	factory := oc.HostRetirementClientFactory
	if factory == nil {
		factory = mlmanage.NewHostRetirementClient
	}
	opts, err := oc.dynamicManagementOptions(user, password)
	if err != nil {
		return nil, err
	}
	return factory(opts), nil
}

func (oc *OperatorContext) ensureDynamicRetirementPVCs(reader client.Reader, sts *appsv1.StatefulSet, pod *corev1.Pod) (bool, error) {
	policy := sts.Spec.PersistentVolumeClaimRetentionPolicy
	if policy != nil && (policy.WhenDeleted == appsv1.DeletePersistentVolumeClaimRetentionPolicyType || policy.WhenScaled == appsv1.DeletePersistentVolumeClaimRetentionPolicyType) {
		original := sts.DeepCopy()
		sts.Spec.PersistentVolumeClaimRetentionPolicy = &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
			WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
			WhenScaled:  appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
		}
		err := oc.Client.Patch(oc.Ctx, sts, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
		return false, err
	}
	for _, name := range PodPVCReferences(pod) {
		pvc := &corev1.PersistentVolumeClaim{}
		if err := reader.Get(oc.Ctx, types.NamespacedName{Namespace: pod.Namespace, Name: name}, pvc); err != nil {
			return false, fmt.Errorf("reading PVC %s before retirement: %w", name, err)
		}
		if pvc.DeletionTimestamp != nil {
			return false, fmt.Errorf("PVC %s is already terminating", name)
		}
		for _, owner := range pvc.OwnerReferences {
			if owner.UID == pod.UID || owner.UID == sts.UID {
				return false, nil
			}
		}
	}
	return true, nil
}
