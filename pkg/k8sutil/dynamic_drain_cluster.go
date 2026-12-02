// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DynamicScaleInBlockedCondition summarizes, on the MarklogicCluster, whether any dynamic group's
// planned scale-in is blocked. The group's status.dynamic.drain record remains authoritative.
const DynamicScaleInBlockedCondition = "DynamicScaleInBlocked"

const maxScaleInBlockedGroupsInMessage = 5

func dynamicDrainTerminal(phase marklogicv1.DynamicDrainPhase) bool {
	return phase == "" || phase == marklogicv1.DynamicDrainPhaseCompleted || phase == marklogicv1.DynamicDrainPhaseCancelled
}

func dynamicDrainRecord(group *marklogicv1.MarklogicGroup) *marklogicv1.DynamicDrainStatus {
	if group == nil || group.Status.Dynamic == nil {
		return nil
	}
	return group.Status.Dynamic.Drain
}

// DynamicDrainExcludedOrdinal returns the pod ordinal HAProxy must not route to while the group's
// planned scale-in operation is active. A cancellation lifts the exclusion only once it has
// verified that the host is still joined and healthy.
func DynamicDrainExcludedOrdinal(group *marklogicv1.MarklogicGroup) (int32, bool) {
	drain := dynamicDrainRecord(group)
	if legacyDynamicDrain(drain) {
		return drain.FromReplicas - 1, drain.FromReplicas > 0
	}
	if drain == nil || dynamicDrainTerminal(drain.Phase) || drain.Target.PodName == "" {
		return 0, false
	}
	if drain.TrafficRestoreAuthorized {
		return 0, false
	}
	return drain.Target.Ordinal, true
}

// DynamicDrainWatchKey changes whenever a child group's drain state affects the owning cluster.
func DynamicDrainWatchKey(group *marklogicv1.MarklogicGroup) string {
	if group == nil || group.Status.Dynamic == nil {
		return ""
	}
	coverage := fmt.Sprintf("%d", group.Status.Dynamic.DesiredReplicas)
	drain := dynamicDrainRecord(group)
	if drain == nil {
		return coverage
	}
	ordinal, excluded := DynamicDrainExcludedOrdinal(group)
	return fmt.Sprintf("%s|%s|%s|%s|%t|%d", coverage, drain.OperationID, drain.Phase, drain.Reason, excluded, ordinal)
}

func (cc *ClusterContext) ownedGroups() ([]marklogicv1.MarklogicGroup, error) {
	groups := &marklogicv1.MarklogicGroupList{}
	reader := cc.APIReader
	if reader == nil {
		reader = cc.Client
	}
	if err := reader.List(cc.Ctx, groups, client.InNamespace(cc.MarklogicCluster.Namespace)); err != nil {
		return nil, err
	}
	owned := make([]marklogicv1.MarklogicGroup, 0, len(groups.Items))
	for _, group := range groups.Items {
		for _, ref := range group.OwnerReferences {
			if ref.Kind == "MarklogicCluster" && ref.UID == cc.MarklogicCluster.UID {
				owned = append(owned, group)
				break
			}
		}
	}
	return owned, nil
}

// dynamicDrainHAProxyExclusions lists, per group, the pod ordinals HAProxy must not route to.
func (cc *ClusterContext) dynamicDrainHAProxyExclusions() (map[string]map[int]bool, error) {
	groups, err := cc.ownedGroups()
	if err != nil {
		return nil, err
	}
	var excluded map[string]map[int]bool
	for i := range groups {
		ordinal, found := DynamicDrainExcludedOrdinal(&groups[i])
		if !found {
			continue
		}
		if excluded == nil {
			excluded = map[string]map[int]bool{}
		}
		name := groups[i].Spec.Name
		if excluded[name] == nil {
			excluded[name] = map[int]bool{}
		}
		excluded[name][int(ordinal)] = true
	}
	return excluded, nil
}

// dynamicScaleInBlockedCondition is True if any dynamic group's scale-in is blocked, Unknown if
// none is known to be blocked but a dynamic group has not been observed, and False otherwise.
func dynamicScaleInBlockedCondition(cluster *marklogicv1.MarklogicCluster, groups []marklogicv1.MarklogicGroup) (metav1.Condition, bool) {
	byName := map[string]*marklogicv1.MarklogicGroup{}
	for i := range groups {
		byName[groups[i].Spec.Name] = &groups[i]
	}
	dynamicGroups := 0
	var blocked, unobserved []string
	for _, spec := range cluster.Spec.MarkLogicGroups {
		if spec == nil || !spec.IsDynamic {
			continue
		}
		dynamicGroups++
		group := byName[spec.Name]
		if group == nil || group.Status.Dynamic == nil {
			unobserved = append(unobserved, spec.Name)
			continue
		}
		if drain := group.Status.Dynamic.Drain; drain != nil && drain.Phase == marklogicv1.DynamicDrainPhaseBlocked {
			blocked = append(blocked, fmt.Sprintf("%s (%s: %s)", spec.Name, drain.Target.PodName, drain.Reason))
			continue
		}
		if !group.Spec.IsDynamic || group.Spec.Replicas == nil || spec.Replicas == nil ||
			*group.Spec.Replicas != *spec.Replicas || group.Status.Dynamic.DesiredReplicas != *spec.Replicas {
			unobserved = append(unobserved, spec.Name)
		}
	}
	if dynamicGroups == 0 {
		return metav1.Condition{}, false
	}
	condition := metav1.Condition{Type: DynamicScaleInBlockedCondition, ObservedGeneration: cluster.Generation}
	switch {
	case len(blocked) > 0:
		condition.Status, condition.Reason = metav1.ConditionTrue, "ScaleInBlocked"
		condition.Message = "planned scale-in is blocked for group(s): " + boundedList(blocked)
	case len(unobserved) > 0:
		condition.Status, condition.Reason = metav1.ConditionUnknown, "GroupsNotObserved"
		condition.Message = "dynamic group status is not available yet for: " + boundedList(unobserved)
	default:
		condition.Status, condition.Reason = metav1.ConditionFalse, "NoScaleInBlocked"
		condition.Message = "no planned dynamic scale-in is blocked"
	}
	return condition, true
}

func boundedList(items []string) string {
	sort.Strings(items)
	if len(items) <= maxScaleInBlockedGroupsInMessage {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:maxScaleInBlockedGroupsInMessage], ", "), len(items)-maxScaleInBlockedGroupsInMessage)
}

// ReconcileDynamicScaleInCondition publishes the DynamicScaleInBlocked summary on the cluster.
func (cc *ClusterContext) ReconcileDynamicScaleInCondition() result.ReconcileResult {
	groups, err := cc.ownedGroups()
	if err != nil {
		return result.Error(fmt.Errorf("listing groups for the %s condition: %w", DynamicScaleInBlockedCondition, err))
	}
	condition, applicable := dynamicScaleInBlockedCondition(cc.MarklogicCluster, groups)
	if !applicable && meta.FindStatusCondition(cc.MarklogicCluster.Status.Conditions, DynamicScaleInBlockedCondition) == nil {
		return result.Continue()
	}
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &marklogicv1.MarklogicCluster{}
		if err := cc.Client.Get(cc.Ctx, client.ObjectKeyFromObject(cc.MarklogicCluster), current); err != nil {
			return err
		}
		if current.UID != cc.MarklogicCluster.UID {
			return errors.New("cluster replaced before recording the dynamic scale-in condition")
		}
		changed := false
		if applicable {
			condition.ObservedGeneration = current.Generation
			changed = meta.SetStatusCondition(&current.Status.Conditions, condition)
		} else {
			changed = meta.RemoveStatusCondition(&current.Status.Conditions, DynamicScaleInBlockedCondition)
		}
		if !changed {
			return nil
		}
		return cc.Client.Status().Update(cc.Ctx, current)
	})
	if err != nil {
		return result.Error(err)
	}
	return result.Continue()
}
