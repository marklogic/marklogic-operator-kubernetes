// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

func (h *reloadHarness) proxyService(t *testing.T) *corev1.Service {
	t.Helper()
	svc := &corev1.Service{}
	if err := h.kube.Get(t.Context(), types.NamespacedName{Namespace: "test", Name: "marklogic-haproxy"}, svc); err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestHAProxyServiceMatchesEffectiveListeners(t *testing.T) {
	for _, pathBased := range []bool{true, false} {
		t.Run(fmt.Sprintf("clusterPathBased=%t", pathBased), func(t *testing.T) {
			h := newReloadHarness(t)
			cr := h.cc.MarklogicCluster
			proxy := cr.Spec.HAProxy
			proxy.PathBasedRouting = &pathBased
			proxy.FrontendPort = 8080
			direct := []marklogicv1.AppServers{{Name: "apps", Port: 18000, TargetPort: 8000}}
			path := []marklogicv1.AppServers{{Name: "admin", Port: 8001, Path: "/admin"}}
			proxy.AppServers = direct
			override := &marklogicv1.HAProxyGroup{Enabled: true, PathBasedRouting: boolPtr(!pathBased), AppServers: path}
			if pathBased {
				proxy.AppServers, override.AppServers = path, direct
			}
			proxy.TcpPorts = &marklogicv1.Tcpports{Enabled: true, Ports: []marklogicv1.TcpPort{
				{Name: "odbc", Port: 15432, TargetPort: 5432},
			}}
			proxy.Stats = marklogicv1.Stats{Enabled: true, Port: 1024}
			other := cr.Spec.MarkLogicGroups[0].DeepCopy()
			other.Name, other.HAProxy = "other", override
			disabled := other.DeepCopy()
			disabled.Name, disabled.HAProxy.Enabled = "disabled", false
			disabled.HAProxy.AppServers = []marklogicv1.AppServers{{Name: "hidden", Port: 9999}}
			cr.Spec.MarkLogicGroups = append(cr.Spec.MarkLogicGroups, other, disabled)
			if err := h.kube.Delete(t.Context(), h.active); err != nil {
				t.Fatal(err)
			}
			if _, err := h.reconcile(t); err != nil {
				t.Fatal(err)
			}
			cfg := h.getConfigMap(t, "marklogic-haproxy").Data["haproxy.cfg"]
			for _, want := range []string{"bind :8080 ", "bind :18000 ", "bind :15432 ", "bind *:1024 ", ".svc.cluster.local:8000 ", ".svc.cluster.local:5432 "} {
				if !strings.Contains(cfg, want) {
					t.Fatalf("expected listener or backend %q", want)
				}
			}
			want := map[int32]string{8080: "frontend", 18000: "apps", 15432: "odbc", 1024: "stats"}
			svc := h.proxyService(t)
			if _, present := svc.Annotations["banzaicloud.com/last-applied"]; present {
				t.Error("Service inherited the Deployment's last-applied annotation")
			}
			ports := svc.Spec.Ports
			for _, p := range ports {
				if p.Name != want[p.Port] || p.Protocol != corev1.ProtocolTCP || p.TargetPort.IntValue() != int(p.Port) {
					t.Errorf("Service does not target its HAProxy listener: %+v", p)
				}
				delete(want, p.Port)
			}
			if len(want) != 0 {
				t.Errorf("missing listeners: %v", want)
			}
		})
	}
}

func TestHAProxyServiceTCPOnlyGroup(t *testing.T) {
	h := newReloadHarness(t)
	cr := h.cc.MarklogicCluster
	cr.Spec.HAProxy.AppServers = nil
	cr.Spec.HAProxy.Stats = marklogicv1.Stats{Enabled: true, Port: 1024}
	cr.Spec.MarkLogicGroups[0].HAProxy = &marklogicv1.HAProxyGroup{
		Enabled: true, TcpPorts: &marklogicv1.Tcpports{Enabled: true, Ports: []marklogicv1.TcpPort{
			{Port: 9001}, {Port: 9002, Name: "stats"}, {Port: 9003, Name: "Bad Name"}, {Port: 9004, Name: "port-9001"},
		}},
	}
	if err := h.kube.Delete(t.Context(), h.active); err != nil {
		t.Fatal(err)
	}
	if _, err := h.reconcile(t); err != nil {
		t.Fatal(err)
	}
	seen := map[string]int32{}
	for _, p := range h.proxyService(t).Spec.Ports {
		if len(validation.IsDNS1123Label(p.Name)) > 0 || seen[p.Name] != 0 || p.Port != 1024 && (p.Port < 9001 || p.Port > 9004) {
			t.Errorf("unexpected port or invalid name: %+v", p)
		}
		seen[p.Name] = p.Port
	}
	if len(seen) != 5 || seen["stats"] != 1024 || seen["port-9001"] != 9004 {
		t.Fatalf("missing listener or renamed a valid port: %v", seen)
	}
}

func TestHAProxyServiceRejectsConflictingBindsBeforeRollout(t *testing.T) {
	h := newReloadHarness(t)
	h.cc.MarklogicCluster.Spec.HAProxy.TcpPorts = &marklogicv1.Tcpports{Enabled: true, Ports: []marklogicv1.TcpPort{{Port: 8001}}}
	if _, err := h.reconcile(t); err == nil || !strings.Contains(err.Error(), "8001") {
		t.Fatalf("expected an error naming the conflicting port: %v", err)
	}
	if err := h.kube.Get(t.Context(), types.NamespacedName{Namespace: "test", Name: "marklogic-haproxy"}, &corev1.Service{}); !apierrors.IsNotFound(err) {
		t.Fatalf("invalid ports reached the Service: %v", err)
	}
}

func TestHAProxyServiceRequiresAnActiveListener(t *testing.T) {
	h := newReloadHarness(t)
	h.cc.MarklogicCluster.Spec.MarkLogicGroups[0].HAProxy = &marklogicv1.HAProxyGroup{Enabled: false}
	if _, err := h.reconcile(t); err == nil || !strings.Contains(err.Error(), "no enabled listeners") {
		t.Fatalf("expected a listener error when all groups are disabled, got %v", err)
	}
}

func TestHAProxyServiceKeepsExternalMetadata(t *testing.T) {
	h := newReloadHarness(t)
	h.cc.SetClusterLabels(map[string]string{"team": "managed"})
	h.cc.SetClusterAnnotations(map[string]string{"example.com/team": "managed"})
	h.useTLS(t, "cert", "tls.pem")
	reconcile := func() {
		t.Helper()
		// Changing the cluster metadata can also update the Deployment.
		for range 3 {
			waiting, err := h.reconcile(t)
			if err != nil {
				t.Fatal(err)
			}
			if !waiting {
				return
			}
		}
		t.Fatal("HAProxy did not converge")
	}
	reconcile()
	svc := h.proxyService(t)
	if svc.Labels["team"] != "managed" || svc.Annotations["example.com/team"] != "managed" {
		t.Fatal("missing managed metadata")
	}
	svc.Labels["external.example/key"] = "keep"
	svc.Annotations["external.example/dns"] = "keep"
	svc.Spec.Type = corev1.ServiceTypeNodePort
	svc.Spec.ClusterIP = "10.0.0.1"
	svc.Spec.Ports[0].NodePort = 31001
	if err := h.kube.Update(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if h.proxyService(t).ResourceVersion != svc.ResourceVersion {
		t.Error("external metadata caused a write")
	}
	h.cc.SetClusterLabels(nil)
	h.cc.SetClusterAnnotations(nil)
	reconcile()
	current := h.proxyService(t)
	if current.Labels["team"] != "" || current.Annotations["example.com/team"] != "" ||
		current.Labels["external.example/key"] != "keep" || current.Annotations["external.example/dns"] != "keep" {
		t.Error("expected to remove only keys previously managed by the operator")
	}
	if !reflect.DeepEqual(current.Spec, svc.Spec) {
		t.Error("lost Service allocations during metadata reconciliation")
	}
	reconcile()
	if h.proxyService(t).ResourceVersion != current.ResourceVersion {
		t.Error("second reconcile wrote a stable Service")
	}
}

func TestHAProxyRejectsRemovingAllListenersBeforeReload(t *testing.T) {
	h := newReloadHarness(t)
	h.useTLS(t, "cert", "tls.pem")
	if _, err := h.reconcile(t); err != nil {
		t.Fatal(err)
	}
	before := h.proxyService(t)
	active := h.getConfigMap(t, "marklogic-haproxy")
	candidate := h.getConfigMap(t, haproxyCandidateConfigMap)
	h.updateCluster(t, func(cr *marklogicv1.MarklogicCluster) {
		cr.Spec.MarkLogicGroups[0].HAProxy = &marklogicv1.HAProxyGroup{Enabled: false}
	})
	if _, err := h.reconcile(t); err == nil || !strings.Contains(err.Error(), "no enabled listeners") {
		t.Fatalf("invalid listener update was accepted: %v", err)
	}
	if status := h.status(t); status == nil || status.Phase != "Failed" || status.ConfigurationHash != "" {
		t.Fatalf("expected Failed status before generating a candidate, got %+v", status)
	}
	if before.ResourceVersion != h.proxyService(t).ResourceVersion ||
		active.ResourceVersion != h.getConfigMap(t, active.Name).ResourceVersion ||
		candidate.ResourceVersion != h.getConfigMap(t, candidate.Name).ResourceVersion {
		t.Fatal("invalid input modified the Service or configuration")
	}
}

func TestHAProxyServiceChangesOnlyAfterCommitAndKeepsNodePorts(t *testing.T) {
	h := newReloadHarness(t)
	h.useTLS(t, "cert", "tls.pem")
	if _, err := h.reconcile(t); err != nil {
		t.Fatal(err)
	}
	svc := h.proxyService(t)
	svc.Spec.Type = corev1.ServiceTypeNodePort
	svc.Spec.ClusterIP = "10.0.0.1"
	svc.Spec.Ports[0].NodePort, svc.Spec.Ports[1].NodePort = 31001, 31002
	if err := h.kube.Update(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	h.updateCluster(t, func(cr *marklogicv1.MarklogicCluster) {
		cr.Spec.HAProxy.TcpPorts = &marklogicv1.Tcpports{Enabled: true, Ports: []marklogicv1.TcpPort{{Name: "sql", Port: 5432}}}
	})
	for _, phase := range []string{"prepared", "applied"} {
		if waiting, err := h.reconcile(t); err != nil || !waiting {
			t.Fatalf("before %s: waiting=%v, err=%v", phase, waiting, err)
		}
		if !reflect.DeepEqual(h.proxyService(t).Spec, svc.Spec) {
			t.Fatalf("changed the Service before %s", phase)
		}
		h.report(t, phase, h.getConfigMap(t, haproxyCandidateConfigMap).Data["hash"])
	}
	if waiting, err := h.reconcile(t); err != nil || waiting {
		t.Fatalf("commit: waiting=%v, err=%v", waiting, err)
	}
	current := h.proxyService(t)
	if current.Spec.ClusterIP != svc.Spec.ClusterIP || current.Spec.Type != svc.Spec.Type || len(current.Spec.Ports) != 3 {
		t.Fatalf("unexpected Service after commit: %+v", current.Spec)
	}
	want := map[int32]int32{8001: 31001, 8002: 31002, 5432: 0}
	for _, p := range current.Spec.Ports {
		if nodePort, ok := want[p.Port]; !ok || nodePort != p.NodePort {
			t.Errorf("lost allocation or exposed unexpected listener: %+v", p)
		}
		delete(want, p.Port)
	}
}

func TestHAProxyServiceKeepsClusterPortNamesAndOrder(t *testing.T) {
	h := newReloadHarness(t)
	cr := h.cc.MarklogicCluster
	proxy := cr.Spec.HAProxy
	proxy.AppServers = []marklogicv1.AppServers{{Name: "manage", Port: 8002}, {Name: "admin", Port: 8001}}
	proxy.Stats = marklogicv1.Stats{Enabled: true, Port: 1024}
	group := cr.Spec.MarkLogicGroups[0].DeepCopy()
	group.Name = "first"
	group.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, AppServers: []marklogicv1.AppServers{
		{Name: "other-admin", Port: 8001}, {Name: "extra", Port: 7000},
	}}
	cr.Spec.MarkLogicGroups = append([]*marklogicv1.MarklogicGroups{group}, cr.Spec.MarkLogicGroups...)
	if err := h.kube.Delete(t.Context(), h.active); err != nil {
		t.Fatal(err)
	}
	if _, err := h.reconcile(t); err != nil {
		t.Fatal(err)
	}
	ports := h.proxyService(t).Spec.Ports
	want := []string{"manage", "admin", "stats", "extra"}
	if len(ports) != len(want) {
		t.Fatalf("unexpected Service ports: %v", ports)
	}
	for i, p := range ports {
		if p.Name != want[i] {
			t.Fatalf("changed legacy port name or order: %v", ports)
		}
	}
}
