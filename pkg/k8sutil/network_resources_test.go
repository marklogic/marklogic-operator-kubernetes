// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"testing"

	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func checkNetworkStep(t *testing.T, step result.ReconcileResult) {
	t.Helper()
	if step.Completed() {
		_, err := step.Output()
		t.Fatalf("unexpected network reconciliation result: %v", err)
	}
}

func mustGenerateIngress(t *testing.T, cc *ClusterContext) *networkingv1.Ingress {
	t.Helper()
	ing, err := cc.generateIngress(cc.MarklogicCluster.Name, cc.MarklogicCluster)
	if err != nil {
		t.Fatal(err)
	}
	return ing
}

func TestClusterNetworkRemovesOmittedRules(t *testing.T) {
	for _, kind := range []string{"ingressTLS", "ingressRules", "egressRules", "selector"} {
		t.Run(kind, func(t *testing.T) {
			h := handlerHarness(t, withHAProxy(true))
			cc := h.context()
			cr := cc.MarklogicCluster
			policy := &cr.Spec.NetworkPolicy
			policy.Enabled = true
			policy.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}
			var obj client.Object
			switch kind {
			case "ingressTLS":
				ing := mustGenerateIngress(t, cc)
				ing.Spec.TLS = []networkingv1.IngressTLS{{SecretName: "old-tls"}}
				obj = ing
			default:
				np := cc.generateNetworkPolicy(cr.Name, cr)
				switch kind {
				case "ingressRules":
					np.Spec.Ingress = []networkingv1.NetworkPolicyIngressRule{{}}
				case "egressRules":
					np.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{}}
				case "selector":
					np.Spec.PodSelector.MatchLabels = map[string]string{"workload": "ml"}
				}
				obj = np
			}
			if err := h.c.Create(cc.Ctx, obj); err != nil {
				t.Fatal(err)
			}
			if kind == "ingressTLS" {
				checkNetworkStep(t, cc.ReconcileIngress())
			} else {
				checkNetworkStep(t, cc.ReconcileNetworkPolicy())
			}
			observed := obj.DeepCopyObject().(client.Object)
			if err := h.c.Get(cc.Ctx, client.ObjectKeyFromObject(obj), observed); err != nil {
				t.Fatal(err)
			}
			switch got := observed.(type) {
			case *networkingv1.Ingress:
				if len(got.Spec.TLS) != 0 {
					t.Error("removed TLS was retained")
				}
			case *networkingv1.NetworkPolicy:
				if len(got.Spec.Ingress)+len(got.Spec.Egress)+len(got.Spec.PodSelector.MatchLabels) != 0 || len(got.Spec.PolicyTypes) != 2 {
					t.Errorf("expected isolation in both directions with no allow rules, got %+v", got.Spec)
				}
			}
		})
	}
}

func TestIngressMetadataAndClass(t *testing.T) {
	h := handlerHarness(t, withHAProxy(true))
	cc := h.context()
	cr := cc.MarklogicCluster
	spec := &cr.Spec.HAProxy.Ingress
	spec.Labels = map[string]string{"user": "one"}
	spec.Annotations = map[string]string{"example.com/user": "one"}
	key := client.ObjectKeyFromObject(cr)
	read := func() *networkingv1.Ingress {
		got := &networkingv1.Ingress{}
		if err := h.c.Get(cc.Ctx, key, got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	checkNetworkStep(t, cc.ReconcileIngress())
	ing := read()
	if ing.Labels["user"] != "one" || ing.Annotations["example.com/user"] != "one" || len(spec.Annotations) != 1 {
		t.Error("missing ingress metadata or mutated parent")
	}
	ing.Labels["external"] = "keep"
	ing.Annotations["example.com/external"] = "keep"
	if err := h.c.Update(cc.Ctx, ing); err != nil {
		t.Fatal(err)
	}
	spec.Labels = nil
	spec.Annotations = nil
	spec.IngressClassName = ""
	checkNetworkStep(t, cc.ReconcileIngress())
	ing = read()
	if ing.Labels["external"] != "keep" || ing.Annotations["example.com/external"] != "keep" || ing.Labels["user"] != "" || ing.Annotations["example.com/user"] != "" || ing.Spec.IngressClassName != nil {
		t.Fatal("expected only the operator-managed fields to be cleared")
	}
	class := "default"
	ing.Spec.IngressClassName = &class
	if err := h.c.Update(cc.Ctx, ing); err != nil {
		t.Fatal(err)
	}
	checkNetworkStep(t, cc.ReconcileIngress())
	if read().ResourceVersion != ing.ResourceVersion {
		t.Error("unexpected write after default class injection")
	}
}

func TestNetworkPolicyDefaults(t *testing.T) {
	h := handlerHarness(t, withHAProxy(true))
	cc := h.context()
	cr := cc.MarklogicCluster
	policy := &cr.Spec.NetworkPolicy
	policy.Enabled = true
	policy.Ingress = []networkingv1.NetworkPolicyIngressRule{{Ports: []networkingv1.NetworkPolicyPort{{}}}}
	policy.Egress = []networkingv1.NetworkPolicyEgressRule{{Ports: []networkingv1.NetworkPolicyPort{{}}}}
	key := client.ObjectKeyFromObject(cr)
	read := func() *networkingv1.NetworkPolicy {
		got := &networkingv1.NetworkPolicy{}
		if err := h.c.Get(cc.Ctx, key, got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	checkNetworkStep(t, cc.ReconcileNetworkPolicy())
	np := read()
	tcp := corev1.ProtocolTCP
	np.Spec.PolicyTypes = []networkingv1.PolicyType{"Ingress", "Egress"}
	np.Spec.Ingress[0].Ports[0].Protocol = &tcp
	np.Spec.Egress[0].Ports[0].Protocol = &tcp
	if np.Annotations == nil {
		np.Annotations = map[string]string{}
	}
	np.Annotations["example.com/external"] = "keep"
	if err := h.c.Update(cc.Ctx, np); err != nil {
		t.Fatal(err)
	}
	checkNetworkStep(t, cc.ReconcileNetworkPolicy())
	if read().ResourceVersion != np.ResourceVersion {
		t.Error("API defaults caused a write")
	}
	if len(policy.PolicyTypes) != 0 || policy.Ingress[0].Ports[0].Protocol != nil || policy.Egress[0].Ports[0].Protocol != nil {
		t.Error("modified parent CR")
	}
	policy.Egress = nil
	checkNetworkStep(t, cc.ReconcileNetworkPolicy())
	np = read()
	if len(np.Spec.PolicyTypes) != 1 || np.Spec.PolicyTypes[0] != "Ingress" || len(np.Spec.Egress) != 0 || np.Annotations["example.com/external"] != "keep" {
		t.Errorf("stale policy or lost external key: %+v", np.Spec)
	}
}

func TestIngressRules(t *testing.T) {
	h := handlerHarness(t, withHAProxy(true))
	cc := h.context()
	cr := cc.MarklogicCluster
	*cr.Spec.HAProxy.PathBasedRouting = true
	ing := mustGenerateIngress(t, cc)
	if port := ing.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Port.Number; port != 80 {
		t.Fatalf("path routing used port %d", port)
	}
	cr.Spec.HAProxy.AppServers[0].Path = ""
	if step := cc.ReconcileIngress(); !step.Completed() {
		t.Fatal("expected a missing Prefix path to be rejected")
	} else if _, err := step.Output(); err == nil {
		t.Fatal("missing path error")
	}
	if h.objectExists(&networkingv1.Ingress{}, cr.Name) {
		t.Fatal("created a route without an explicit path")
	}
}

func TestIngressMetadataLegacy(t *testing.T) {
	h := handlerHarness(t, withHAProxy(true))
	cc := h.context()
	cr := cc.MarklogicCluster
	ing := mustGenerateIngress(t, cc)
	ing.Annotations = map[string]string{"example.com/unknown": "keep", networkFieldsAnnotation: "invalid"}
	if err := h.c.Create(cc.Ctx, ing); err != nil {
		t.Fatal(err)
	}
	cr.Spec.HAProxy.Ingress.IngressClassName = ""
	cr.Spec.HAProxy.Ingress.Host = "test.example.com"
	checkNetworkStep(t, cc.ReconcileIngress())
	got := &networkingv1.Ingress{}
	if err := h.c.Get(cc.Ctx, client.ObjectKeyFromObject(ing), got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.IngressClassName == nil || *got.Spec.IngressClassName != "alb" || got.Annotations["example.com/unknown"] != "keep" || got.Spec.Rules[0].Host != "test.example.com" {
		t.Fatal("legacy ownership must preserve the existing class and external keys")
	}
}
