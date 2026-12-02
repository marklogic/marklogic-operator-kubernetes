// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/haproxyreload"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	dynamicHAProxyDrainedCondition   = "DynamicHAProxyDrained"
	dynamicMarkLogicDrainedCondition = "DynamicMarkLogicDrained"
)

func observeDynamicHAProxyDrain(ctx context.Context, reader client.Reader, cluster *marklogicv1.MarklogicCluster, hash string, now time.Time, requireDrainedWorkers bool) (metav1.ConditionStatus, string, string, *int32) {
	unknown := func(message string) (metav1.ConditionStatus, string, string, *int32) {
		return metav1.ConditionUnknown, "DynamicHAProxyVerificationFailed", message, nil
	}
	reload := cluster.Status.HAProxyReload
	if reload == nil || reload.Phase != "Success" || reload.ConfigurationHash != hash || reload.ObservedGeneration != cluster.Generation {
		return unknown("holding scale-in until every HAProxy replica activates the backend exclusion configuration")
	}
	config := &corev1.ConfigMap{}
	key := types.NamespacedName{Namespace: cluster.Namespace, Name: "marklogic-haproxy"}
	if err := reader.Get(ctx, key, config); err != nil {
		return unknown(fmt.Sprintf("reading committed HAProxy configuration: %v", err))
	}
	if haproxyreload.Hash([]byte(config.Data["haproxy.cfg"])) != hash {
		return unknown("committed HAProxy configuration does not match the backend exclusion")
	}
	candidate := &corev1.ConfigMap{}
	key.Name = haproxyCandidateConfigMap
	if err := reader.Get(ctx, key, candidate); err != nil {
		return unknown(fmt.Sprintf("reading HAProxy reload candidate: %v", err))
	}
	if candidate.Data["phase"] != "idle" || candidate.Data["hash"] != hash || candidate.Data["transaction"] == "" {
		return unknown("a HAProxy configuration transaction is still in progress")
	}
	reports := &corev1.ConfigMap{}
	key.Name = haproxyReloadStatusMap
	if err := reader.Get(ctx, key, reports); err != nil {
		return unknown(fmt.Sprintf("reading HAProxy worker observations: %v", err))
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(cluster.Namespace),
		client.MatchingLabels(getHAProxySelectorLabels(cluster.Name))); err != nil {
		return unknown(fmt.Sprintf("listing HAProxy replicas: %v", err))
	}
	// Unlike reload coordination, retirement must also account for terminating
	// proxies: they may still own connections to the retiring MarkLogic host.
	if len(pods.Items) == 0 || len(pods.Items) != int(cluster.Spec.HAProxy.ReplicaCount) {
		return unknown("HAProxy replica coverage is incomplete or a rollout is still in progress")
	}
	oldWorkers := int32(0)
	for _, pod := range pods.Items {
		var report haproxyreload.PodStatus
		if pod.UID == "" || !podIsReady(&pod) {
			return unknown(fmt.Sprintf("HAProxy pod %s is terminating or not ready", pod.Name))
		}
		if err := json.Unmarshal([]byte(reports.Data[pod.Name]), &report); err != nil {
			return unknown(fmt.Sprintf("HAProxy pod %s has no valid worker observation", pod.Name))
		}
		if report.PodUID != string(pod.UID) || report.Phase != "active" || report.Hash != hash ||
			report.Transaction != candidate.Data["transaction"] || !report.ProcessesVerified || report.WorkerPID <= 0 ||
			report.OldWorkers < 0 || report.ObservedAt == nil || now.Sub(*report.ObservedAt) > 15*time.Second ||
			report.ObservedAt.After(now.Add(5*time.Second)) {
			return unknown(fmt.Sprintf("HAProxy pod %s has stale, incomplete or mismatched worker observations", pod.Name))
		}
		if report.OldWorkers > math.MaxInt32-int(oldWorkers) {
			return unknown("HAProxy old-worker count exceeds the supported observation range")
		}
		oldWorkers += int32(report.OldWorkers)
	}
	if requireDrainedWorkers && oldWorkers > 0 {
		return metav1.ConditionFalse, "DynamicHAProxyConnectionsDraining",
			fmt.Sprintf("backend exclusion is active; waiting for %d old HAProxy workers to finish existing connections naturally", oldWorkers), &oldWorkers
	}
	if !requireDrainedWorkers {
		return metav1.ConditionTrue, "DynamicHAProxyConfigurationVerified",
			"current configuration is active on every HAProxy replica with fresh verified worker observations", &oldWorkers
	}
	return metav1.ConditionTrue, "DynamicHAProxyDrained",
		"backend exclusion is active on every HAProxy replica and no old workers remain; MarkLogic queue checks are required before retirement", &oldWorkers
}

func (oc *OperatorContext) setDynamicDrainCondition(conditionType string, status metav1.ConditionStatus, reason, message string) error {
	patch := client.MergeFrom(oc.MarklogicGroup.DeepCopy())
	if meta.SetStatusCondition(&oc.MarklogicGroup.Status.Conditions, metav1.Condition{
		Type: conditionType, Status: status, Reason: reason, Message: message,
		ObservedGeneration: oc.MarklogicGroup.Generation, LastTransitionTime: metav1.Now(),
	}) {
		if err := oc.Client.Status().Patch(oc.Ctx, oc.MarklogicGroup, patch); err != nil {
			return err
		}
	}
	return nil
}
