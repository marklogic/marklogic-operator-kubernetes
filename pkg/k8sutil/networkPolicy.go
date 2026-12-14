// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
)

func generateNetworkPolicyDef(networkPolicyMeta metav1.ObjectMeta, ownerRef metav1.OwnerReference, cr *marklogicv1.MarklogicCluster) *networkingv1.NetworkPolicy {
	networkPolicySpec := (&networkingv1.NetworkPolicySpec{
		PolicyTypes: cr.Spec.NetworkPolicy.PolicyTypes,
		PodSelector: cr.Spec.NetworkPolicy.PodSelector,
		Ingress:     cr.Spec.NetworkPolicy.Ingress,
		Egress:      cr.Spec.NetworkPolicy.Egress,
	}).DeepCopy()
	// Match API defaulting without mutating the CR or resetting an explicit
	// policy type when the last allow rule is removed.
	if len(networkPolicySpec.PolicyTypes) == 0 {
		networkPolicySpec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
		if len(networkPolicySpec.Egress) > 0 {
			networkPolicySpec.PolicyTypes = append(networkPolicySpec.PolicyTypes, networkingv1.PolicyTypeEgress)
		}
	}
	defaultPorts := func(ports []networkingv1.NetworkPolicyPort) {
		for i := range ports {
			if ports[i].Protocol == nil {
				ports[i].Protocol = ptr.To(corev1.ProtocolTCP)
			}
		}
	}
	for _, rule := range networkPolicySpec.Ingress {
		defaultPorts(rule.Ports)
	}
	for _, rule := range networkPolicySpec.Egress {
		defaultPorts(rule.Ports)
	}
	networkPolicyDef := &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{
			Kind:       "NetworkPolicy",
			APIVersion: networkingv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: networkPolicyMeta,
		Spec:       *networkPolicySpec,
	}
	networkPolicyDef.SetOwnerReferences(append(networkPolicyDef.GetOwnerReferences(), ownerRef))
	return networkPolicyDef
}

func (cc *ClusterContext) getNetworkPolicy(namespace string, networkPolicyName string) (*networkingv1.NetworkPolicy, error) {
	logger := cc.ReqLogger

	networkPolicy := &networkingv1.NetworkPolicy{}
	err := cc.Client.Get(cc.Ctx, types.NamespacedName{Name: networkPolicyName, Namespace: namespace}, networkPolicy)
	if err != nil {
		logger.Info("MarkLogic NetworkPolicy get action failed")
		return nil, err
	}
	logger.Info("MarkLogic NetworkPolicy get action is successful")
	return networkPolicy, nil
}

func (cc *ClusterContext) generateNetworkPolicy(networkPolicyName string, cr *marklogicv1.MarklogicCluster) *networkingv1.NetworkPolicy {
	labels := cc.GetClusterLabels(cr.GetObjectMeta().GetName())
	annotations := cc.GetClusterAnnotations()
	netObjectMeta := generateObjectMeta(networkPolicyName, cr.Namespace, labels, annotations)
	networkPolicy := generateNetworkPolicyDef(netObjectMeta, marklogicClusterAsOwner(cr), cr)
	return networkPolicy
}

func (cc *ClusterContext) ReconcileNetworkPolicy() result.ReconcileResult {
	logger := cc.ReqLogger
	logger.Info("NetworkPolicy::Reconciling MarkLogic NetworkPolicy")
	client := cc.Client
	cr := cc.MarklogicCluster
	networkPolicyName := cr.ObjectMeta.Name
	currentNetworkPolicy, err := cc.getNetworkPolicy(cr.Namespace, networkPolicyName)
	networkPolicyDef := cc.generateNetworkPolicy(networkPolicyName, cr)
	if err != nil {
		if errors.IsNotFound(err) {
			logger.Info("MarkLogic NetworkPolicy not found, creating a new one")
			if _, _, err := syncNetworkMetadata(&networkPolicyDef.ObjectMeta, &networkPolicyDef.ObjectMeta, ""); err != nil {
				return result.Error(err)
			}
			err = client.Create(cc.Ctx, networkPolicyDef)
			if err != nil {
				logger.Info("MarkLogic NetworkPolicy creation has failed")
				return result.Error(err)
			}
			logger.Info("MarkLogic NetworkPolicy creation is successful")
		} else {
			logger.Error(err, "MarkLogic NetworkPolicy creation has failed")
			return result.Error(err)
		}
	} else {
		logger.Info("MarkLogic NetworkPolicy already exists")
		if err := cc.verifyClusterResource(currentNetworkPolicy); err != nil {
			return result.Error(err)
		}
		changed, _, err := syncNetworkMetadata(&currentNetworkPolicy.ObjectMeta, &networkPolicyDef.ObjectMeta, "")
		if err != nil {
			return result.Error(err)
		}
		if changed || !equality.Semantic.DeepEqual(currentNetworkPolicy.Spec, networkPolicyDef.Spec) {
			currentNetworkPolicy.Spec = networkPolicyDef.Spec
			err := cc.Client.Update(cc.Ctx, currentNetworkPolicy)
			if err != nil {
				logger.Error(err, "Error updating NetworkPolicy")
				return result.Error(err)
			}
			logger.Info("MarkLogic NetworkPolicy is updated")
		}
	}
	return result.Continue()
}

// Deprecated: createNetworkPolicy is currently unused but kept for future use
// nolint:unused
func (oc *OperatorContext) createNetworkPolicy(namespace string, networkPolicy *networkingv1.NetworkPolicy) error {
	logger := oc.ReqLogger
	client := oc.Client
	err := client.Create(oc.Ctx, networkPolicy)
	if err != nil {
		logger.Error(err, "MarkLogic NetworkPolicy creation has failed")
		return err
	}
	logger.Info("MarkLogic NetworkPolicy creation is successful")
	return nil
}
