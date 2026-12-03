// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"fmt"
	"strings"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/haproxyreload"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
		if err := oc.drainReader().Get(oc.Ctx, types.NamespacedName{Name: ownerRef.Name, Namespace: oc.MarklogicGroup.Namespace}, cluster); err != nil {
			return nil, err
		}
		if cluster.UID != ownerRef.UID {
			return nil, fmt.Errorf("owning MarklogicCluster %s was replaced", ownerRef.Name)
		}
		return cluster, nil
	}
	return nil, nil
}

// haproxyServesGroup reports routing intent, not the configuration running on existing proxies.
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

// absentDynamicHAProxy verifies that no proxies remain and no controller can recreate them.
func (oc *OperatorContext) absentDynamicHAProxy(cluster *marklogicv1.MarklogicCluster) (bool, error) {
	reader := oc.drainReader()
	options := []client.ListOption{client.InNamespace(cluster.Namespace), client.MatchingLabels(getHAProxySelectorLabels(cluster.Name))}
	pods := &corev1.PodList{}
	if err := reader.List(oc.Ctx, pods, options...); err != nil {
		return false, fmt.Errorf("listing HAProxy pods for absence verification: %w", err)
	}
	if len(pods.Items) != 0 {
		return false, nil
	}
	deployment := &appsv1.Deployment{}
	if err := reader.Get(oc.Ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: "marklogic-haproxy"}, deployment); err != nil {
		if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("reading HAProxy deployment for absence verification: %w", err)
		}
	} else if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 0 {
		return false, nil
	}
	replicaSets := &appsv1.ReplicaSetList{}
	if err := reader.List(oc.Ctx, replicaSets, options...); err != nil {
		return false, fmt.Errorf("listing HAProxy ReplicaSets for absence verification: %w", err)
	}
	for _, rs := range replicaSets.Items {
		if rs.Spec.Replicas == nil || *rs.Spec.Replicas != 0 {
			return false, nil
		}
	}
	return true, nil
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
		if cluster != nil && reason == "the group is not listed in the cluster specification" {
			return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationUnknown}, fmt.Errorf("%s", reason)
		}
		if cluster == nil {
			return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationNotApplicable, Message: reason}, nil
		}
		absent, err := oc.absentDynamicHAProxy(cluster)
		if err != nil {
			return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationUnknown}, err
		}
		if absent {
			return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationNotApplicable,
				Message: reason + "; live absence of HAProxy pods and active replica controllers verified"}, nil
		}
		// Disabled routing does not stop existing proxies. Verify exclusion even during cancellation.
		wantRoutable = false
	}

	namespace := oc.MarklogicGroup.Namespace
	unknown := func(format string, args ...any) (haproxyDrainObservation, error) {
		return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationUnknown, Message: fmt.Sprintf(format, args...)}, nil
	}
	sts := &appsv1.StatefulSet{}
	if err := oc.drainReader().Get(oc.Ctx, types.NamespacedName{Name: oc.MarklogicGroup.Spec.Name, Namespace: namespace}, sts); err != nil {
		return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationUnknown}, fmt.Errorf("reading routed StatefulSet: %w", err)
	}
	if statefulSetOrdinalStart(sts) != 0 {
		return unknown("HAProxy backend generation does not support nonzero StatefulSet start ordinals")
	}
	if cluster.Spec.HAProxy == nil {
		return unknown("HAProxy configuration was removed but live proxies or active replica controllers remain")
	}
	if cluster.Spec.HAProxy.PathBasedRouting == nil {
		return unknown("HAProxy routing configuration has not been defaulted")
	}
	for _, entry := range cluster.Spec.MarkLogicGroups {
		if entry != nil && entry.Replicas == nil {
			return unknown("parent replica intent has not been defaulted")
		}
	}
	if err := validateHAProxySpec(cluster); err != nil {
		return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationUnknown}, err
	}
	committed := &corev1.ConfigMap{}
	if err := oc.drainReader().Get(oc.Ctx, types.NamespacedName{Name: "marklogic-haproxy", Namespace: namespace}, committed); err != nil {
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
	desired, _, err := generateDynamicDrainHAProxyData(oc.Ctx, oc.drainReader(), cluster)
	if err != nil {
		return haproxyDrainObservation{State: marklogicv1.DynamicDrainObservationUnknown}, err
	}
	if haproxyreload.Hash([]byte(desired["haproxy.cfg"])) != hash {
		return unknown("the committed HAProxy configuration does not match current intent")
	}
	status, _, message, oldWorkers := observeDynamicHAProxyDrain(oc.Ctx, oc.drainReader(), cluster, hash, time.Now(), requireDrainedWorkers)
	observation := haproxyDrainObservation{ConfigHash: hash, State: marklogicv1.DynamicDrainObservationUnknown, Message: message, OldWorkers: oldWorkers}
	if status != metav1.ConditionTrue {
		return observation, nil
	}
	observation.State = marklogicv1.DynamicDrainObservationVerified
	observation.Serving, observation.Confirmed = cluster.Spec.HAProxy.ReplicaCount, cluster.Spec.HAProxy.ReplicaCount
	if wantRoutable {
		observation.Message = fmt.Sprintf("%d HAProxy replicas route to %s", observation.Confirmed, podName)
	} else {
		observation.Message = fmt.Sprintf("%d HAProxy replicas exclude %s", observation.Confirmed, podName)
	}
	return observation, nil
}
