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
	for _, entry := range effective.Spec.MarkLogicGroups {
		if entry == nil {
			continue
		}
		group := &marklogicv1.MarklogicGroup{}
		if err := reader.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: entry.Name}, group); err != nil {
			if apierrors.IsNotFound(err) && !dynamicAutoscalingEnabled(entry.Dynamic) {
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
		if group.Status.Dynamic == nil || group.Status.Dynamic.Drain == nil {
			continue
		}
		d := group.Status.Dynamic.Drain
		if !metav1.IsControlledBy(group, cluster) {
			return nil, false, fmt.Errorf("group %s retirement ownership cannot be verified", entry.Name)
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
	cc := &ClusterContext{Ctx: ctx, Client: nil, APIReader: reader, MarklogicCluster: cluster}
	excluded, err := cc.dynamicDrainHAProxyExclusions()
	if err != nil {
		return nil, false, err
	}
	return generateHAProxyConfigMapDataExcluding(ctx, effective, excluded), committed || len(excluded) > 0, nil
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
	useTLS := oc.MarklogicGroup.Spec.Tls != nil && oc.MarklogicGroup.Spec.Tls.EnableOnDefaultAppServers
	return factory(mlmanage.ClientOptions{
		Host: oc.MarklogicGroup.Spec.BootstrapHost, Username: user, Password: password,
		UseTLS: useTLS, InsecureSkipVerify: useTLS,
	}), nil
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
