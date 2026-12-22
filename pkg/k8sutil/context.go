// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"fmt"
	"maps"

	"github.com/go-logr/logr"
	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/mlmanage"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	controllerClient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type OperatorContext struct {
	Ctx                         context.Context
	Labels                      map[string]string
	Annotations                 map[string]string
	Request                     *reconcile.Request
	Client                      controllerClient.Client
	Scheme                      *runtime.Scheme
	MarklogicGroup              *marklogicv1.MarklogicGroup
	ReqLogger                   logr.Logger
	Recorder                    record.EventRecorder
	Services                    []*corev1.Service
	StatefulSets                []*appsv1.StatefulSet
	VACValidator                *VolumeAttributesClassValidator
	APIReader                   controllerClient.Reader
	WorkloadClientFactory       func(mlmanage.ClientOptions) mlmanage.WorkloadClient
	HostRetirementClientFactory func(mlmanage.ClientOptions) mlmanage.HostRetirementClient
}

type ClusterContext struct {
	Ctx              context.Context
	Labels           map[string]string
	Annotations      map[string]string
	Request          *reconcile.Request
	Client           controllerClient.Client
	Scheme           *runtime.Scheme
	MarklogicCluster *marklogicv1.MarklogicCluster
	ReqLogger        logr.Logger
	Recorder         record.EventRecorder

	// APIReader reads uncached; when nil the cached Client is used.
	APIReader controllerClient.Reader
	// CredentialClientFactory builds the object storage credential client; nil uses the default.
	CredentialClientFactory func(mlmanage.ClientOptions) mlmanage.CredentialClient
	HAProxyReloaderImage    string

	Services     []*corev1.Service
	StatefulSets []*appsv1.StatefulSet
}

func CreateOperatorContext(
	ctx context.Context,
	request *reconcile.Request,
	client controllerClient.Client,
	scheme *runtime.Scheme,
	rec record.EventRecorder) (*OperatorContext, error) {

	oc := &OperatorContext{}
	reqLogger := log.FromContext(ctx)
	oc.Ctx = ctx
	oc.Request = request
	oc.Client = client
	oc.Scheme = scheme
	oc.ReqLogger = reqLogger
	oc.Recorder = rec
	oc.Labels = map[string]string{}
	oc.Annotations = map[string]string{}
	mlg := &marklogicv1.MarklogicGroup{}
	if err := retrieveMarkLogicGroup(oc, request, mlg); err != nil {
		oc.ReqLogger.Error(err, "Failed to retrieve MarkLogicServer")
		return nil, err
	}
	oc.MarklogicGroup = mlg
	oc.SetOperatorLabels(oc.MarklogicGroup.GetLabels())
	oc.SetOperatorAnnotations(oc.MarklogicGroup.GetAnnotations())

	oc.ReqLogger.Info("==== CreateOperatorContext")

	oc.ReqLogger = oc.ReqLogger.WithValues("ML server name", mlg.Spec.Name)
	log.IntoContext(ctx, oc.ReqLogger)

	return oc, nil
}

func CreateClusterContext(
	ctx context.Context,
	request *reconcile.Request,
	client controllerClient.Client,
	scheme *runtime.Scheme,
	rec record.EventRecorder) (*ClusterContext, error) {

	cc := &ClusterContext{}
	reqLogger := log.FromContext(ctx)
	cc.Ctx = ctx
	cc.Request = request
	cc.Client = client
	cc.Scheme = scheme
	cc.ReqLogger = reqLogger
	cc.Recorder = rec
	cc.Labels = map[string]string{}
	cc.Annotations = map[string]string{}
	mlc := &marklogicv1.MarklogicCluster{}
	if err := retrieveMarklogicCluster(cc, request, mlc); err != nil {
		cc.ReqLogger.Error(err, "Failed to retrieve MarkLogicCluster")
		return nil, err
	}
	cc.MarklogicCluster = mlc
	cc.SetClusterLabels(cc.MarklogicCluster.GetLabels())
	cc.SetClusterAnnotations(cc.MarklogicCluster.GetAnnotations())
	cc.ReqLogger.Info("==== CreateOperatorContext")

	// cc.ReqLogger = cc.ReqLogger.WithValues("ML server name")
	log.IntoContext(ctx, cc.ReqLogger)

	return cc, nil
}

func retrieveMarkLogicGroup(oc *OperatorContext, request *reconcile.Request, mlg *marklogicv1.MarklogicGroup) error {
	err := oc.Client.Get(oc.Ctx, request.NamespacedName, mlg)
	return err
}

func retrieveMarklogicCluster(cc *ClusterContext, request *reconcile.Request, mlc *marklogicv1.MarklogicCluster) error {
	err := cc.Client.Get(cc.Ctx, request.NamespacedName, mlc)
	return err
}

func (cc *ClusterContext) GetMarkLogicCluster() *marklogicv1.MarklogicCluster {
	return cc.MarklogicCluster
}

func (oc *OperatorContext) GetMarkLogicServer() *marklogicv1.MarklogicGroup {
	return oc.MarklogicGroup
}

// A group can be recreated with the same name while its old children still exist.
func (oc *OperatorContext) verifyGroupResource(obj controllerClient.Object, kind string) error {
	group := oc.MarklogicGroup
	if group.UID == "" || !metav1.IsControlledBy(obj, group) || obj.GetDeletionTimestamp() != nil {
		return fmt.Errorf("cannot reconcile %s %s/%s: terminating or not controlled by MarklogicGroup %s", kind, obj.GetNamespace(), obj.GetName(), group.Name)
	}
	return nil
}

func (cc *ClusterContext) verifyClusterResource(obj controllerClient.Object) error {
	cluster := cc.MarklogicCluster
	if cluster.UID == "" || !metav1.IsControlledBy(obj, cluster) || obj.GetDeletionTimestamp() != nil {
		return fmt.Errorf("%T %s is terminating or not controlled by MarklogicCluster %s", obj, controllerClient.ObjectKeyFromObject(obj), cluster.Name)
	}
	return nil
}

func (oc *OperatorContext) GetLogger() logr.Logger {
	return oc.ReqLogger
}

func (oc *OperatorContext) GetClient() controllerClient.Client {
	return oc.Client
}

func (oc *OperatorContext) GetContext() context.Context {
	return oc.Ctx
}

func (cc *ClusterContext) GetClusterLabels(name string) map[string]string {
	defaultLabels := getSelectorLabels(name)
	mergedLabels := map[string]string{}
	if len(cc.Labels) > 0 {
		for k, v := range defaultLabels {
			mergedLabels[k] = v
		}
		for k, v := range cc.Labels {
			if _, ok := defaultLabels[k]; !ok {
				mergedLabels[k] = v
			}
		}
	} else {
		return defaultLabels
	}
	return mergedLabels
}

func (cc *ClusterContext) GetHAProxyLabels(name string) map[string]string {
	defaultHaproxyLabels := getHAProxySelectorLabels(name)
	mergedLabels := map[string]string{}
	if len(cc.Labels) > 0 {
		for k, v := range defaultHaproxyLabels {
			mergedLabels[k] = v
		}
		for k, v := range cc.Labels {
			if _, ok := defaultHaproxyLabels[k]; !ok {
				mergedLabels[k] = v
			}
		}
	} else {
		return defaultHaproxyLabels
	}
	return mergedLabels
}

func (cc *ClusterContext) GetClusterAnnotations() map[string]string {
	// Child-specific overrides must not affect siblings or the parent context.
	annotations := make(map[string]string, len(cc.Annotations))
	maps.Copy(annotations, cc.Annotations)
	return annotations
}

func (cc *ClusterContext) SetClusterLabels(labels map[string]string) {
	cc.Labels = labels
}

func (cc *ClusterContext) SetClusterAnnotations(annotations map[string]string) {
	cc.Annotations = propagatedAnnotations(annotations)
}

func (oc *OperatorContext) GetOperatorLabels(name string) map[string]string {
	defaultLabels := getSelectorLabels(name)
	mergedLabels := map[string]string{}
	if len(oc.Labels) > 0 {
		for k, v := range defaultLabels {
			mergedLabels[k] = v
		}
		for k, v := range oc.Labels {
			if _, ok := defaultLabels[k]; !ok {
				mergedLabels[k] = v
			}
		}
	} else {
		return defaultLabels
	}
	return mergedLabels
}

func (oc *OperatorContext) GetOperatorAnnotations() map[string]string {
	return oc.Annotations
}

func (oc *OperatorContext) SetOperatorLabels(labels map[string]string) {
	oc.Labels = labels
}

func (oc *OperatorContext) SetOperatorAnnotations(annotations map[string]string) {
	oc.Annotations = propagatedAnnotations(annotations)
}

// ReconcileRequestAnnotation triggers a cluster reconcile without being propagated to child resources.
const ReconcileRequestAnnotation = "marklogic.progress.com/reconcile-request"

// propagatedAnnotations copies the map and drops keys that must not reach child resources.
func propagatedAnnotations(annotations map[string]string) map[string]string {
	if annotations == nil {
		return nil
	}
	copied := make(map[string]string, len(annotations))
	for key, value := range annotations {
		copied[key] = value
	}
	delete(copied, "kubectl.kubernetes.io/last-applied-configuration")
	delete(copied, "e2e.marklogic.progress.com/reconcile-kick")
	delete(copied, ReconcileRequestAnnotation)
	delete(copied, volumeAttributesClassAdmissionRetryAnnotation)
	delete(copied, DynamicDrainRetryAnnotation)
	return copied
}
