// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"fmt"
	"maps"

	"github.com/cisco-open/k8s-objectmatcher/patch"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
)

type serviceParameters struct {
	StsName     string
	IsDynamic   bool
	Ports       []corev1.ServicePort
	Type        corev1.ServiceType
	Annotations map[string]string
}

func generateServiceParams(cr *marklogicv1.MarklogicGroup) serviceParameters {
	return serviceParameters{
		StsName:     cr.Spec.Name,
		IsDynamic:   cr.Spec.IsDynamic,
		Type:        cr.Spec.Service.Type,
		Ports:       cr.Spec.Service.AdditionalPorts,
		Annotations: maps.Clone(cr.Spec.Service.Annotations),
	}
}

func generateServicePorts() []corev1.ServicePort {
	return []corev1.ServicePort{
		{
			Name:       "health-check",
			Port:       7997,
			TargetPort: intstr.FromInt(int(7997)),
			Protocol:   corev1.ProtocolTCP,
		},
		{
			Name:       "xdqp-port1",
			Port:       7998,
			TargetPort: intstr.FromInt(int(7998)),
			Protocol:   corev1.ProtocolTCP,
		},
		{
			Name:       "xdqp-port2",
			Port:       7999,
			TargetPort: intstr.FromInt(int(7999)),
			Protocol:   corev1.ProtocolTCP,
		},
		{
			Name:       "app-services",
			Port:       8000,
			TargetPort: intstr.FromInt(int(8000)),
			Protocol:   corev1.ProtocolTCP,
		},
		{
			Name:       "admin",
			Port:       8001,
			TargetPort: intstr.FromInt(int(8001)),
			Protocol:   corev1.ProtocolTCP,
		},
		{
			Name:       "manage",
			Port:       8002,
			TargetPort: intstr.FromInt(int(8002)),
			Protocol:   corev1.ProtocolTCP,
		},
	}
}

func generateServiceDef(serviceMeta metav1.ObjectMeta, ownerRef metav1.OwnerReference, params serviceParameters) *corev1.Service {
	svcSpec := corev1.ServiceSpec{
		Selector: getSelectorLabelsByComponent(params.StsName, params.IsDynamic),
		Ports:    append(params.Ports, generateServicePorts()...),
	}
	if serviceMeta.Name == params.StsName+"-cluster" {
		svcSpec.Type = params.Type
	} else {
		svcSpec.ClusterIP = "None"
		svcSpec.PublishNotReadyAddresses = true
	}
	service := &corev1.Service{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Service",
			APIVersion: "v1",
		},
		ObjectMeta: serviceMeta,
		Spec:       svcSpec,
	}
	service.SetOwnerReferences(append(service.GetOwnerReferences(), ownerRef))
	return service
}

func (oc *OperatorContext) generateService(svcName string, cr *marklogicv1.MarklogicGroup) *corev1.Service {
	labels := oc.GetOperatorLabels(cr.Spec.Name)
	groupLabels := cr.Spec.Labels
	for key, value := range groupLabels {
		labels[key] = value
	}
	labels["app.kubernetes.io/component"] = getMarkLogicComponentLabel(cr.Spec.IsDynamic)
	svcParams := generateServiceParams(cr)
	svcObjectMeta := generateObjectMeta(svcName, cr.Namespace, labels, svcParams.Annotations)
	service := generateServiceDef(svcObjectMeta, marklogicServerAsOwner(cr), svcParams)
	return service
}

func (oc *OperatorContext) ReconcileServices() result.ReconcileResult {
	logger := oc.ReqLogger
	logger.Info("service::Reconciling MarkLogic Service")
	client := oc.Client
	cr := oc.MarklogicGroup
	headlessSvcName := cr.Spec.Name
	svcName := cr.Spec.Name + "-cluster"
	services := []string{headlessSvcName, svcName}
	for _, service := range services {
		currentSvc := &corev1.Service{}
		svcNsName := types.NamespacedName{Name: service, Namespace: cr.Namespace}
		err := client.Get(oc.Ctx, svcNsName, currentSvc)
		svcDef := oc.generateService(service, cr)
		if err != nil {
			if errors.IsNotFound(err) {
				logger.Info("MarkLogic service not found, creating a new one")
				if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(svcDef); err != nil {
					logger.Error(err, "Failed to set last applied annotation for MarkLogic service")
				}
				err = client.Create(oc.Ctx, svcDef)
				if err != nil {
					logger.Info("MarkLogic service creation has failed")
					return result.Error(err)
				}
				logger.Info("MarkLogic service creation is successful")
			} else {
				logger.Error(err, "MarkLogic service creation has failed")
				return result.Error(err)
			}
		} else {
			if err := oc.verifyGroupResource(currentSvc, "Service"); err != nil {
				return result.Error(err)
			}
			if service == headlessSvcName && currentSvc.Spec.ClusterIP != corev1.ClusterIPNone {
				return result.Error(fmt.Errorf("governing Service %s/%s must be headless; its ClusterIP is immutable, plan a controlled Service replacement", cr.Namespace, service))
			}
			patchDiff, err := patch.DefaultPatchMaker.Calculate(currentSvc, svcDef,
				patch.IgnoreStatusFields(),
				patch.IgnoreVolumeClaimTemplateTypeMetaAndStatus(),
				patch.IgnoreField("kind"), patch.IgnoreField("apiVersion"))

			if err != nil {
				logger.Error(err, "Error calculating patch")
				return result.Error(err)
			}
			if !patchDiff.IsEmpty() {
				logger.Info("MarkLogic service spec is different from the MarkLogicGroup spec, updating the service")
				// Recording a live resourceVersion as desired state makes every
				// subsequent reconcile update the same Service again.
				if err := patch.DefaultAnnotator.SetLastAppliedAnnotation(svcDef); err != nil {
					return result.Error(err)
				}
				currentSvc.Spec = svcDef.Spec
				currentSvc.Annotations = svcDef.Annotations
				currentSvc.Labels = svcDef.Labels
				err := oc.Client.Update(oc.Ctx, currentSvc)
				if err != nil {
					logger.Error(err, "Error updating MarkLogic service")
					return result.Error(err)
				}
			} else {
				logger.Info("MarkLogic service spec is the same")
			}
		}
	}
	return result.Continue()
}
