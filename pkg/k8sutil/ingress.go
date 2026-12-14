// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"fmt"

	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
)

func generateIngressDef(ingressMeta metav1.ObjectMeta, ownerRef metav1.OwnerReference, cr *marklogicv1.MarklogicCluster) *networkingv1.Ingress {
	pathType := networkingv1.PathTypePrefix
	var ingressRules []networkingv1.IngressRule
	for _, appServer := range cr.Spec.HAProxy.AppServers {
		port := appServer.Port
		if routing := cr.Spec.HAProxy.PathBasedRouting; routing != nil && *routing {
			port = cr.Spec.HAProxy.FrontendPort
		}
		ingressRules = append(ingressRules, networkingv1.IngressRule{
			Host: cr.Spec.HAProxy.Ingress.Host,
			IngressRuleValue: networkingv1.IngressRuleValue{
				HTTP: &networkingv1.HTTPIngressRuleValue{
					Paths: []networkingv1.HTTPIngressPath{
						{Path: appServer.Path,
							PathType: &pathType,
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: "marklogic-haproxy",
									Port: networkingv1.ServiceBackendPort{
										Number: port,
									},
								},
							},
						},
					},
				},
			},
		})
	}
	ingressRules = append(ingressRules, cr.Spec.HAProxy.Ingress.AdditionalHosts...)

	ingressSpec := networkingv1.IngressSpec{
		Rules: ingressRules,
	}
	if cr.Spec.HAProxy.Ingress.IngressClassName != "" {
		ingressSpec.IngressClassName = &cr.Spec.HAProxy.Ingress.IngressClassName
	}
	if cr.Spec.HAProxy.Ingress.TLS != nil {
		ingressSpec.TLS = cr.Spec.HAProxy.Ingress.TLS
	}
	ingressDef := &networkingv1.Ingress{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Ingress",
			APIVersion: networkingv1.SchemeGroupVersion.String(),
		},
		ObjectMeta: ingressMeta,
		Spec:       ingressSpec,
	}
	ingressDef.SetOwnerReferences(append(ingressDef.GetOwnerReferences(), ownerRef))
	return ingressDef
}

func (cc *ClusterContext) getIngress(namespace string, ingressName string) (*networkingv1.Ingress, error) {
	logger := cc.ReqLogger

	var ingress = &networkingv1.Ingress{}
	err := cc.Client.Get(cc.Ctx, types.NamespacedName{Name: ingressName, Namespace: namespace}, ingress)
	if err != nil {
		logger.Info("MarkLogic Ingress get action failed")
		return nil, err
	}
	logger.Info("MarkLogic Ingress get action is successful")
	return ingress, nil
}

func (cc *ClusterContext) generateIngress(ingressName string, cr *marklogicv1.MarklogicCluster) *networkingv1.Ingress {
	labels := cc.GetClusterLabels(cr.GetObjectMeta().GetName())
	for k, v := range cr.Spec.HAProxy.Ingress.Labels {
		if _, reserved := labels[k]; !reserved {
			labels[k] = v
		}
	}
	annotations := cr.Spec.HAProxy.Ingress.Annotations
	ingressObjectMeta := generateObjectMeta(ingressName, cr.Namespace, labels, annotations)
	ingress := generateIngressDef(ingressObjectMeta, marklogicClusterAsOwner(cr), cr)
	return ingress
}

func (cc *ClusterContext) ReconcileIngress() result.ReconcileResult {
	logger := cc.ReqLogger
	logger.Info("Ingress::Reconciling MarkLogic Ingress")
	client := cc.Client
	cr := cc.MarklogicCluster
	for i, app := range cr.Spec.HAProxy.AppServers {
		if app.Path == "" {
			return result.Error(fmt.Errorf("spec.haproxy.appServers[%d].path is required for Prefix ingress routing", i))
		}
	}
	ingressName := cr.ObjectMeta.Name
	currentIngress, err := cc.getIngress(cr.Namespace, ingressName)
	ingressDef := cc.generateIngress(ingressName, cr)
	if err != nil {
		if errors.IsNotFound(err) {
			logger.Info("MarkLogic Ingress not found, creating a new one")
			if _, _, err := syncNetworkMetadata(&ingressDef.ObjectMeta, &ingressDef.ObjectMeta, cr.Spec.HAProxy.Ingress.IngressClassName); err != nil {
				return result.Error(err)
			}
			err = client.Create(cc.Ctx, ingressDef)
			if err != nil {
				logger.Info("MarkLogic Ingress creation has failed")
				return result.Error(err)
			}
			logger.Info("MarkLogic Ingress creation is successful")
			cc.Recorder.Event(cc.MarklogicCluster, "Normal", "IngressCreated", "MarkLogic Ingress creation is successful")
		} else {
			logger.Error(err, "MarkLogic Ingress creation has failed")
			return result.Error(err)
		}
	} else {
		logger.Info("MarkLogic Ingress already exists")
		if err := cc.verifyClusterResource(currentIngress); err != nil {
			return result.Error(err)
		}
		changed, previousClass, err := syncNetworkMetadata(&currentIngress.ObjectMeta, &ingressDef.ObjectMeta, cr.Spec.HAProxy.Ingress.IngressClassName)
		if err != nil {
			return result.Error(err)
		}
		if current := currentIngress.Spec.IngressClassName; ingressDef.Spec.IngressClassName == nil && current != nil && *current != previousClass {
			// Keep a default assigned at admission, including on older installs.
			ingressDef.Spec.IngressClassName = current
		}
		if changed || !equality.Semantic.DeepEqual(currentIngress.Spec, ingressDef.Spec) {
			currentIngress.Spec = ingressDef.Spec
			err := cc.Client.Update(cc.Ctx, currentIngress)
			if err != nil {
				logger.Error(err, "Error updating Ingress")
				return result.Error(err)
			}
			logger.Info("MarkLogic Ingress is updated")
		}
	}
	return result.Continue()
}

// Deprecated: createIngress is currently unused but kept for future use
// nolint:unused
func (cc *ClusterContext) createIngress(namespace string) error {
	logger := cc.ReqLogger
	client := cc.Client
	cr := cc.MarklogicCluster
	ingressName := cr.ObjectMeta.Name + "-ingress"
	ingress := cc.generateIngress(ingressName, cr)
	err := client.Create(cc.Ctx, ingress)
	if err != nil {
		logger.Error(err, "MarkLogic ingress creation has failed")
		return err
	}
	logger.Info("MarkLogic service ingress is successful")
	return nil
}
