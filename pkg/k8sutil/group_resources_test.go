// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"fmt"
	"testing"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestGroupServiceNames(t *testing.T) {
	for _, name := range []string{"data", "data-cluster"} {
		t.Run(name, func(t *testing.T) {
			group := &marklogicv1.MarklogicGroup{Spec: marklogicv1.MarklogicGroupSpec{Name: name}}
			group.Spec.Service.Type = corev1.ServiceTypeLoadBalancer
			oc := &OperatorContext{MarklogicGroup: group}
			headless := oc.generateService(name, group)
			external := oc.generateService(name+"-cluster", group)
			if headless.Spec.ClusterIP != corev1.ClusterIPNone || !headless.Spec.PublishNotReadyAddresses || headless.Spec.Type == corev1.ServiceTypeLoadBalancer {
				t.Errorf("governing Service %s is not headless", name)
			}
			if external.Spec.ClusterIP == corev1.ClusterIPNone || external.Spec.Type != corev1.ServiceTypeLoadBalancer {
				t.Errorf("wrong client Service for %s", name)
			}
		})
	}
}

func TestGroupResourcesRejectForeignOwner(t *testing.T) {
	for _, resource := range []string{"service", "scripts", "statefulset", "resize"} {
		t.Run(resource, func(t *testing.T) {
			scheme, group, sts, validator := resizeRecoveryFixture(t, "profile")
			foreign := group.DeepCopy()
			foreign.UID = "other-group"
			owner := marklogicServerAsOwner(foreign)
			sts.OwnerReferences = []metav1.OwnerReference{owner}
			group.Spec.Image = testUpdatedMarkLogicImage
			svc := generateServiceDef(generateObjectMeta(group.Name, group.Namespace, nil, nil), owner, generateServiceParams(group))
			svc.Spec.Selector = map[string]string{"existing": "owner"}
			scripts := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: group.Name + "-scripts", Namespace: group.Namespace, OwnerReferences: []metav1.OwnerReference{owner}}, Data: map[string]string{"keep": "value"}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(group).WithObjects(group, sts, svc, scripts).Build()
			oc := &OperatorContext{Ctx: context.Background(), MarklogicGroup: group, Client: c, VACValidator: validator}
			var target client.Object
			var err error
			switch resource {
			case "service":
				target = svc
				if step := oc.ReconcileServices(); step.Completed() {
					_, err = step.Output()
				}
			case "scripts":
				target = scripts
				if step := oc.ReconcileConfigMap(); step.Completed() {
					_, err = step.Output()
				}
			case "statefulset":
				target = sts
				_, err = oc.ReconcileStatefulset()
			case "resize":
				target = sts
				if step := oc.ReconcileVolumeResizeValidation(); step.Completed() {
					_, err = step.Output()
				}
			}
			if err == nil {
				t.Error("did not reject resource controlled by another group")
			}
			after := target.DeepCopyObject().(client.Object)
			if getErr := c.Get(oc.Ctx, client.ObjectKeyFromObject(target), after); getErr != nil || target.GetResourceVersion() != after.GetResourceVersion() {
				t.Errorf("foreign %s changed, version %s -> %s, get error %v", resource, target.GetResourceVersion(), after.GetResourceVersion(), getErr)
			}
		})
	}
}

func TestGroupAnnotationIsolation(t *testing.T) {
	cluster := &marklogicv1.MarklogicCluster{Spec: marklogicv1.MarklogicClusterSpec{
		MarkLogicGroups: []*marklogicv1.MarklogicGroups{
			{Name: "a", Annotations: map[string]string{"own": "a", "common": "override"}},
			{Name: "b"},
		},
	}}
	cc := &ClusterContext{Annotations: map[string]string{"common": "parent"}}
	def := func(i int) *marklogicv1.MarklogicGroup {
		return cc.GenerateMarkLogicGroupDef(cluster, i, generateMarkLogicGroupParams(cluster, i, generateMarkLogicClusterParams(cluster)))
	}
	a, b := def(0), def(1)
	if a.Annotations["own"] != "a" || b.Annotations["own"] != "" || b.Annotations["common"] != "parent" || cc.Annotations["common"] != "parent" {
		t.Fatalf("group annotations leaked, a=%v b=%v parent=%v", a.Annotations, b.Annotations, cc.Annotations)
	}
	cc.Annotations = nil
	if def(0).Annotations["own"] != "a" {
		t.Fatal("lost group annotations when cluster has none")
	}
}

func TestObjectStorageRejectsUnverifiedBootstrap(t *testing.T) {
	for _, scenario := range []string{"missing group", "foreign group", "missing service", "foreign service", "incorrect selector"} {
		t.Run(scenario, func(t *testing.T) {
			h := newOSHarnessWithoutBootstrap(t, nil)
			h.seedBothSecrets()
			ctx := context.Background()
			group, svc := bootstrapFixture(h.cluster())
			h.seedBootstrapWorkload(group)
			if scenario == "foreign group" {
				group.OwnerReferences[0].UID = "foreign"
			}
			if scenario == "foreign service" {
				svc.OwnerReferences[0].UID = "foreign"
			}
			if scenario == "incorrect selector" {
				svc.Spec.Selector["app.kubernetes.io/instance"] = "unrelated"
			}
			if scenario != "missing group" {
				if err := h.c.Create(ctx, group); err != nil {
					t.Fatal(err)
				}
			}
			if scenario != "missing service" {
				if err := h.c.Create(ctx, svc); err != nil {
					t.Fatal(err)
				}
			}
			res := h.mustReconcile()
			if h.creds.probes != 0 || len(h.creds.aws) != 0 || len(h.creds.azure) != 0 || res.RequeueAfter == 0 {
				t.Fatalf("unverified bootstrap got probes=%d puts=%d requeue=%v", h.creds.probes, len(h.creds.aws)+len(h.creds.azure), res.RequeueAfter)
			}
			for _, provider := range objectStorageProviders {
				assertPhase(t, h.entry(provider), marklogicv1.ObjectStoragePhasePending, marklogicv1.ObjectStorageReasonBootstrapNotReady)
			}
			if scenario == "missing service" {
				if err := h.c.Create(ctx, svc); err != nil {
					t.Fatal(err)
				}
				h.mustReconcile()
				if h.creds.probes != 1 || len(h.creds.aws) != 1 || len(h.creds.azure) != 1 {
					t.Fatal("did not recover after the service was created")
				}
			}
		})
	}
}

func TestResizeRejectsUnsafeRestarts(t *testing.T) {
	for _, scenario := range []string{"foreign", "terminating", "unrelated ready pod", "stale group"} {
		t.Run(scenario, func(t *testing.T) {
			oc := newResizeTestContext(t, resizeTestInput{currentSize: "20Gi", desiredSize: "50Gi", replicas: 1})
			sts, err := oc.GetStatefulSet("testns", "dnode")
			if err != nil {
				t.Fatal(err)
			}
			status := &marklogicv1.VolumeResizeStatus{OperationID: "restart", Phase: marklogicv1.VolumeResizePhaseRestartingPods, TargetSize: "50Gi",
				PVCStatuses: []marklogicv1.PVCResizeStatus{{Name: "datadir-dnode-0", PodName: "dnode-0", State: marklogicv1.PVCResizeStateRestartPending, RestartRequired: true}},
			}
			pod := newGroupPod("dnode-0", true)
			switch scenario {
			case "stale group":
				oc.MarklogicGroup.UID = "previous"
				if err := oc.patchResizeStatus(status); err == nil {
					t.Fatal("stale reconciler updated replacement group status")
				}
				return
			case "foreign":
				pod.OwnerReferences[0].UID = "unrelated"
				replacePod(t, oc, pod)
				oc.processPodRestarts(status, sts)
				if err := oc.Client.Get(oc.Ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
					t.Fatalf("foreign Pod deleted: %v", err)
				}
			case "terminating":
				pod.Finalizers = []string{"example.com/hold"}
				replacePod(t, oc, pod)
				if err := oc.Client.Delete(oc.Ctx, pod); err != nil {
					t.Fatal(err)
				}
				status.ActivePVC = "datadir-dnode-0"
				status.Phase = marklogicv1.VolumeResizePhaseWaitingForPodsReady
				oc.processPodsReadyWait(status, sts)
				if status.ActivePVC == "" {
					t.Fatal("marked terminating Pod as restarted")
				}
			case "unrelated ready pod":
				if err := oc.Client.Delete(oc.Ctx, pod); err != nil {
					t.Fatal(err)
				}
				other := newGroupPod("dnode-haproxy", true)
				other.OwnerReferences[0].UID = "another"
				replacePod(t, oc, other)
			}
			if ready, err := oc.areStatefulSetPodsReady(sts); err != nil || ready {
				t.Fatalf("unverified pods should not satisfy readiness: %v, %v", ready, err)
			}
		})
	}
}

func TestClusterNetworkResources(t *testing.T) {
	for _, kind := range []string{"Ingress", "NetworkPolicy"} {
		for _, foreign := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/foreign-%t", kind, foreign), func(t *testing.T) {
				h := handlerHarness(t, withHAProxy(true))
				cc := h.context()
				cr := cc.MarklogicCluster
				cr.Spec.NetworkPolicy.Enabled = true
				var obj client.Object
				reconcile := cc.ReconcileIngress
				if kind == "Ingress" {
					obj = mustGenerateIngress(t, cc)
				} else {
					obj = cc.generateNetworkPolicy(cr.Name, cr)
					reconcile = cc.ReconcileNetworkPolicy
				}
				obj.SetFinalizers([]string{"example.com/controller"})
				if foreign {
					obj.GetOwnerReferences()[0].UID = "unrelated"
				}
				if err := h.c.Create(cc.Ctx, obj); err != nil {
					t.Fatal(err)
				}
				ver := obj.GetResourceVersion()
				cr.Spec.HAProxy.Ingress.Host = "new.example.test"
				cr.Spec.NetworkPolicy.PodSelector.MatchLabels = map[string]string{"workload": "ml"}
				var err error
				if step := reconcile(); step.Completed() {
					_, err = step.Output()
				}
				if (err != nil) != foreign {
					t.Errorf("update should only fail for a foreign object, got %v", err)
				}
				observed := obj.DeepCopyObject().(client.Object)
				if getErr := h.c.Get(cc.Ctx, client.ObjectKeyFromObject(obj), observed); getErr != nil {
					t.Fatal(getErr)
				}
				if len(observed.GetFinalizers()) != 1 || (ver == observed.GetResourceVersion()) != foreign {
					t.Fatal("lost finalizer, skipped an owned update, or overwrote a foreign resource")
				}
				if !foreign {
					switch current := observed.(type) {
					case *networkingv1.Ingress:
						rule := current.Spec.Rules[0]
						if rule.Host != "new.example.test" || rule.HTTP.Paths[0].Backend.Service.Port.Number != 8000 {
							t.Errorf("port-based Ingress must use the HAProxy listener, got %+v", rule)
						}
					case *networkingv1.NetworkPolicy:
						if current.Spec.PodSelector.MatchLabels["workload"] != "ml" {
							t.Fatal("network policy not updated")
						}
					}
				}
			})
		}
	}
}
