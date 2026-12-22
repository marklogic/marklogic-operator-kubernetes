// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"fmt"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func dynamicAutoscalingEnabled(config *marklogicv1.DynamicGroupConfig) bool {
	return config != nil && config.Autoscaling != nil && config.Autoscaling.Enabled
}

func dynamicGroupReplicaIntent(cluster *marklogicv1.MarklogicCluster, entry *marklogicv1.MarklogicGroups, group *marklogicv1.MarklogicGroup) (int32, error) {
	if cluster == nil || entry == nil || group == nil || !entry.IsDynamic || !group.Spec.IsDynamic ||
		group.Name != entry.Name || group.Spec.Name != entry.Name || group.Namespace != cluster.Namespace ||
		!metav1.IsControlledBy(group, cluster) || group.DeletionTimestamp != nil {
		return 0, fmt.Errorf("dynamic group identity or ownership cannot be verified")
	}
	if dynamicAutoscalingEnabled(entry.Dynamic) != dynamicAutoscalingEnabled(group.Spec.Dynamic) {
		return 0, fmt.Errorf("parent and group autoscaling configuration do not match")
	}
	if group.Spec.Replicas == nil || *group.Spec.Replicas < 0 {
		return 0, fmt.Errorf("dynamic group replicas are not valid")
	}
	if !dynamicAutoscalingEnabled(entry.Dynamic) && (entry.Replicas == nil || *entry.Replicas != *group.Spec.Replicas) {
		return 0, fmt.Errorf("parent and group replica intent do not match")
	}
	return *group.Spec.Replicas, nil
}

func (oc *OperatorContext) observeGroupScale() error {
	group := oc.MarklogicGroup
	reader := oc.drainReader()
	sts := &appsv1.StatefulSet{}
	replicas := int32(0)
	selector := labels.SelectorFromSet(getSelectorLabelsByComponent(group.Spec.Name, group.Spec.IsDynamic)).String()
	if err := reader.Get(oc.Ctx, client.ObjectKey{Namespace: group.Namespace, Name: group.Spec.Name}, sts); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("observing group scale: %w", err)
		}
	} else {
		if !metav1.IsControlledBy(sts, group) {
			return fmt.Errorf("observing group scale: StatefulSet ownership cannot be verified")
		}
		if sts.Spec.Selector == nil {
			return fmt.Errorf("observing group scale: StatefulSet selector is missing")
		}
		podSelector, err := metav1.LabelSelectorAsSelector(sts.Spec.Selector)
		if err != nil {
			return fmt.Errorf("observing group scale: invalid StatefulSet selector: %w", err)
		}
		if podSelector.Empty() {
			return fmt.Errorf("observing group scale: StatefulSet selector must not select all pods")
		}
		selector, replicas = podSelector.String(), sts.Status.Replicas
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &marklogicv1.MarklogicGroup{}
		if err := reader.Get(oc.Ctx, client.ObjectKeyFromObject(group), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != group.UID {
			return fmt.Errorf("observing group scale: group identity changed")
		}
		if current.Status.Replicas == replicas && current.Status.Selector == selector {
			return nil
		}
		before := current.DeepCopy()
		current.Status.Replicas, current.Status.Selector = replicas, selector
		return oc.Client.Status().Patch(oc.Ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
}
