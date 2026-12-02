// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/haproxyreload"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// haproxyDrainObservation describes whether HAProxy can still route to a draining target.
type haproxyDrainObservation struct {
	State      marklogicv1.DynamicDrainObservationState
	ConfigHash string
	Serving    int32
	Confirmed  int32
	OldWorkers *int32
	Message    string
}

func (o haproxyDrainObservation) settled() bool {
	return o.State == marklogicv1.DynamicDrainObservationVerified || o.State == marklogicv1.DynamicDrainObservationNotApplicable
}

// owningCluster returns the MarklogicCluster that owns the group, or nil when the group is standalone.
func (oc *OperatorContext) owningCluster() (*marklogicv1.MarklogicCluster, error) {
	for _, ownerRef := range oc.MarklogicGroup.OwnerReferences {
		if ownerRef.Kind != "MarklogicCluster" {
			continue
		}
		cluster := &marklogicv1.MarklogicCluster{}
		if err := oc.Client.Get(oc.Ctx, types.NamespacedName{Name: ownerRef.Name, Namespace: oc.MarklogicGroup.Namespace}, cluster); err != nil {
			return nil, err
		}
		if cluster.UID != ownerRef.UID {
			return nil, fmt.Errorf("owning MarklogicCluster %s was replaced", ownerRef.Name)
		}
		return cluster, nil
	}
	return nil, nil
}

// haproxyServesGroup reports whether the cluster's HAProxy configuration routes to this group.
func haproxyServesGroup(cluster *marklogicv1.MarklogicCluster, groupName string) (bool, string) {
	if cluster == nil {
		return false, "group is not owned by a MarklogicCluster; no operator-managed HAProxy routes to it"
	}
	if cluster.Spec.HAProxy == nil || !cluster.Spec.HAProxy.Enabled {
		return false, "HAProxy is disabled for the cluster"
	}
	for _, group := range cluster.Spec.MarkLogicGroups {
		if group == nil || group.Name != groupName {
			continue
		}
		if group.HAProxy != nil && !group.HAProxy.Enabled {
			return false, "the group is excluded from HAProxy"
		}
		return true, ""
	}
	return false, "the group is not listed in the cluster specification"
}

// haproxyTargetAddress is the server address HAProxy uses for a pod, followed by the port separator.
func haproxyTargetAddress(group *marklogicv1.MarklogicGroup, podName string) string {
	return dynamicPodFQDN(group, podName) + ":"
}

// observeHAProxyTarget verifies, from current configuration and the reloader's per-pod reports,
// whether every HAProxy pod that may serve traffic runs a committed configuration in which the
// target is routable (wantRoutable) or excluded. requireDrainedWorkers additionally requires that no
// worker of an earlier configuration, which could still hold a connection to the target, remains.
func (oc *OperatorContext) observeHAProxyTarget(podName string, wantRoutable, requireDrainedWorkers bool) (haproxyDrainObservation, error) {
	cluster, err := oc.owningCluster()
	if err != nil {
		return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationUnknown}, fmt.Errorf("reading owning MarklogicCluster: %w", err)
	}
	if serves, reason := haproxyServesGroup(cluster, oc.MarklogicGroup.Spec.Name); !serves {
		return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationNotApplicable, Message: reason}, nil
	}

	namespace := oc.MarklogicGroup.Namespace
	unknown := func(format string, args ...any) (haproxyDrainObservation, error) {
		return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationUnknown, Message: fmt.Sprintf(format, args...)}, nil
	}
	committed := &corev1.ConfigMap{}
	if err := oc.Client.Get(oc.Ctx, types.NamespacedName{Name: "marklogic-haproxy", Namespace: namespace}, committed); err != nil {
		if apierrors.IsNotFound(err) {
			return unknown("the committed HAProxy configuration does not exist yet")
		}
		return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationUnknown}, fmt.Errorf("reading committed HAProxy configuration: %w", err)
	}
	config, found := committed.Data["haproxy.cfg"]
	if !found || strings.TrimSpace(config) == "" {
		return unknown("the committed HAProxy configuration is empty")
	}
	routable := strings.Contains(config, haproxyTargetAddress(oc.MarklogicGroup, podName))
	if routable != wantRoutable {
		if wantRoutable {
			return unknown("the committed HAProxy configuration does not route to %s yet", podName)
		}
		return unknown("the committed HAProxy configuration still routes to %s", podName)
	}
	hash := haproxyreload.Hash([]byte(config))

	statusMap := &corev1.ConfigMap{}
	if err := oc.Client.Get(oc.Ctx, types.NamespacedName{Name: haproxyReloadStatusMap, Namespace: namespace}, statusMap); err != nil {
		if apierrors.IsNotFound(err) {
			return unknown("HAProxy replicas have not reported their configuration yet")
		}
		return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationUnknown}, fmt.Errorf("reading HAProxy reload reports: %w", err)
	}
	pods := &corev1.PodList{}
	if err := oc.Client.List(oc.Ctx, pods, client.InNamespace(namespace), client.MatchingLabels(getHAProxySelectorLabels(cluster.Name))); err != nil {
		return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationUnknown}, fmt.Errorf("listing HAProxy pods: %w", err)
	}

	observation := haproxyDrainObservation{ConfigHash: hash}
	oldWorkers := int32(0)
	var pending []string
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		observation.Serving++
		if pod.DeletionTimestamp != nil {
			// A terminating replica may still serve connections opened before deletion.
			pending = append(pending, pod.Name+" (terminating)")
			continue
		}
		var report haproxyreload.PodStatus
		raw := statusMap.Data[pod.Name]
		if raw == "" || json.Unmarshal([]byte(raw), &report) != nil {
			pending = append(pending, pod.Name+" (no report)")
			continue
		}
		// Only steady-state reports describe what the pod runs, including its draining workers.
		if report.Phase != "active" || report.Hash != hash {
			pending = append(pending, pod.Name+" (configuration not active)")
			continue
		}
		if requireDrainedWorkers && report.OldWorkers > 0 {
			oldWorkers += int32(report.OldWorkers)
			pending = append(pending, fmt.Sprintf("%s (%d earlier workers still draining)", pod.Name, report.OldWorkers))
			continue
		}
		observation.Confirmed++
	}
	if requireDrainedWorkers {
		observation.OldWorkers = &oldWorkers
	}
	if len(pending) > 0 {
		sort.Strings(pending)
		observation.State = marklogicv1.DynamicDrainObservationUnknown
		observation.Message = "waiting for HAProxy replicas: " + strings.Join(pending, ", ")
		return observation, nil
	}
	observation.State = marklogicv1.DynamicDrainObservationVerified
	if wantRoutable {
		observation.Message = fmt.Sprintf("%d HAProxy replicas route to %s", observation.Confirmed, podName)
	} else {
		observation.Message = fmt.Sprintf("%d HAProxy replicas exclude %s", observation.Confirmed, podName)
	}
	return observation, nil
}
