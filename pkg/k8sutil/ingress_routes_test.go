// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestIngressUsesEffectiveHAProxyListeners(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		cluster, group, mixed bool
		want                  int32
	}{
		{"direct", false, false, false, 18000},
		{"path", true, true, false, 8080},
		{"group enables path", false, true, false, 8080},
		{"group disables path", true, false, false, 18000},
		{"both prefer direct", false, true, true, 18000},
		{"both prefer path", true, false, true, 8080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := handlerHarness(t, withHAProxy(true))
			cc := h.context()
			cr := cc.MarklogicCluster
			proxy := cr.Spec.HAProxy
			proxy.PathBasedRouting = boolPtr(tc.cluster)
			proxy.FrontendPort = 8080
			proxy.AppServers[0].Port = 18000 // The MarkLogic backend still listens on 8000.
			group := cr.Spec.MarkLogicGroups[0]
			group.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, PathBasedRouting: boolPtr(tc.group)}
			if tc.mixed {
				other := group.DeepCopy()
				other.Name, other.HAProxy = "other", nil
				cr.Spec.MarkLogicGroups = append(cr.Spec.MarkLogicGroups, other)
			}
			if err := validateHAProxySpec(cr); err != nil {
				t.Fatal(err)
			}
			checkNetworkStep(t, cc.ReconcileIngress())
			ing := &networkingv1.Ingress{}
			if err := h.c.Get(cc.Ctx, client.ObjectKeyFromObject(cr), ing); err != nil {
				t.Fatal(err)
			}
			path := ing.Spec.Rules[0].HTTP.Paths[0]
			port := path.Backend.Service.Port.Number
			if path.Path != "/console" || port != tc.want || path.Backend.Service.Name != "marklogic-haproxy" {
				t.Fatalf("unexpected ingress route %s -> %s:%d, want port %d", path.Path, path.Backend.Service.Name, port, tc.want)
			}
			cfg := generateHAProxyConfig(cc.Ctx, cr)
			ports, err := haproxyServicePorts(proxy, cfg)
			if err != nil {
				t.Fatal(err)
			}
			exposed := false
			for _, p := range ports {
				if p.Port == port && p.TargetPort.IntValue() == int(port) {
					exposed = true
				}
			}
			frontend := generateFrontendConfig(cr, cfg)
			_, listener, bound := strings.Cut(frontend, fmt.Sprintf("bind :%d ", port))
			listener, _, _ = strings.Cut(listener, "\nfrontend ")
			route := "default_backend marklogic-18000-8000-backend"
			if port == proxy.FrontendPort {
				route = "use_backend marklogic-8000-console-path-backend if { path /console }"
			}
			if !exposed || !bound || !strings.Contains(listener, route) || !strings.Contains(generateBackendConfig(cr, cfg), ":8000 resolvers") {
				t.Fatalf("ingress port %d has no matching Service, bind or backend: %v\n%s", port, ports, frontend)
			}
		})
	}
}

func TestIngressResolvesEachAppAfterGroupOverrides(t *testing.T) {
	h := handlerHarness(t, withHAProxy(true))
	cc := h.context()
	cr := cc.MarklogicCluster
	proxy := cr.Spec.HAProxy
	proxy.AppServers = []marklogicv1.AppServers{
		{Port: 18000, TargetPort: 8000, Path: "/team/console"},
		{Port: 8002, Path: "/manage"},
	}
	additional := networkingv1.IngressRule{Host: "other.example.test"}
	proxy.Ingress.AdditionalHosts = []networkingv1.IngressRule{additional}
	group := cr.Spec.MarkLogicGroups[0]
	group.HAProxy = &marklogicv1.HAProxyGroup{
		Enabled: true, PathBasedRouting: boolPtr(true),
		AppServers: []marklogicv1.AppServers{{Port: 8000, Path: "/team/console"}},
	}
	other := group.DeepCopy()
	other.Name = "other"
	other.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, PathBasedRouting: boolPtr(false),
		AppServers: []marklogicv1.AppServers{{Port: 8002, TargetPort: 8002}, {Port: 8001, Path: "/not-public"}},
	}
	cr.Spec.MarkLogicGroups = append(cr.Spec.MarkLogicGroups, other)
	for _, preferPath := range []bool{true, false} {
		proxy.PathBasedRouting = boolPtr(preferPath)
		if err := validateHAProxySpec(cr); err != nil {
			t.Fatal(err)
		}
		rules := mustGenerateIngress(t, cc).Spec.Rules
		if len(rules) != 3 || !reflect.DeepEqual(rules[2], additional) {
			t.Fatalf("expected only cluster apps and the explicit additional host, got %v", rules)
		}
		for i, want := range []int32{proxy.FrontendPort, 8002} {
			path := rules[i].HTTP.Paths[0]
			if path.Path != proxy.AppServers[i].Path || path.Backend.Service.Port.Number != want {
				t.Errorf("app %d: expected %s on %d, got %s on %d", i, proxy.AppServers[i].Path, want, path.Path, path.Backend.Service.Port.Number)
			}
		}
		cr.Spec.MarkLogicGroups[0], cr.Spec.MarkLogicGroups[1] = cr.Spec.MarkLogicGroups[1], cr.Spec.MarkLogicGroups[0]
	}
}

func TestIngressRejectsAmbiguousPathTargets(t *testing.T) {
	h := handlerHarness(t, withHAProxy(true))
	cr := h.context().MarklogicCluster
	cr.Spec.HAProxy.PathBasedRouting = boolPtr(true)
	group := cr.Spec.MarkLogicGroups[0].DeepCopy()
	group.Name = "other"
	group.HAProxy = &marklogicv1.HAProxyGroup{
		Enabled: true, AppServers: []marklogicv1.AppServers{{Port: 8001, Path: "/console"}},
	}
	cr.Spec.MarkLogicGroups = append(cr.Spec.MarkLogicGroups, group)
	if err := validateHAProxySpec(cr); err == nil || !strings.Contains(err.Error(), "/console") {
		t.Fatalf("expected a conflict on /console, got %v", err)
	}
}

func TestIngressHonorsEffectivePathPrefixes(t *testing.T) {
	for _, tc := range []struct{ public, group string }{
		{"/team", "/team/"}, {"/team/", "/team"}, {"/", "/"},
	} {
		t.Run(tc.public+" to "+tc.group, func(t *testing.T) {
			cr := handlerHarness(t, withHAProxy(true)).context().MarklogicCluster
			proxy := cr.Spec.HAProxy
			proxy.FrontendPort = 8080
			proxy.AppServers = []marklogicv1.AppServers{{Port: 18000, TargetPort: 8000, Path: tc.public}}
			cr.Spec.MarkLogicGroups[0].HAProxy = &marklogicv1.HAProxyGroup{
				Enabled: true, PathBasedRouting: boolPtr(true), AppServers: []marklogicv1.AppServers{{Port: 8000, Path: tc.group}},
			}
			cfg := effectiveHAProxyListeners(cr)
			rules, err := ingressRules(proxy, cfg)
			if err != nil || len(rules) != 1 || rules[0].HTTP.Paths[0].Backend.Service.Port.Number != 8080 {
				t.Fatalf("expected the shared path listener: rules=%v err=%v", rules, err)
			}
			front := generateFrontendConfig(cr, cfg)
			if strings.Contains(front, "// }") || !strings.Contains(front, "{ path_beg "+strings.TrimSuffix(tc.public, "/")+"/ }") {
				t.Fatalf("incorrect prefix match: %s", front)
			}
			if proxy.AppServers[0].Path != tc.public || cr.Spec.MarkLogicGroups[0].HAProxy.AppServers[0].Path != tc.group {
				t.Fatal("building routes changed the input")
			}
		})
	}
}

func TestIngressRejectsConflictingPrefixes(t *testing.T) {
	for _, name := range []string{"direct", "direct trailing slash", "path", "additional host", "group has no path"} {
		t.Run(name, func(t *testing.T) {
			cr := handlerHarness(t, withHAProxy(true)).context().MarklogicCluster
			proxy := cr.Spec.HAProxy
			proxy.PathBasedRouting = boolPtr(false)
			proxy.AppServers = []marklogicv1.AppServers{{Port: 18000, TargetPort: 8000, Path: "/team"}}
			other := marklogicv1.AppServers{Port: 18030, TargetPort: 8030, Path: "/team/"}
			switch name {
			case "additional host":
				pathType := networkingv1.PathTypePrefix
				proxy.Ingress.AdditionalHosts = []networkingv1.IngressRule{{
					Host: proxy.Ingress.Host, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{Path: other.Path, PathType: &pathType, Backend: networkingv1.IngressBackend{
							Service: &networkingv1.IngressServiceBackend{Name: "different", Port: networkingv1.ServiceBackendPort{Number: 18030}},
						}}},
					}},
				}}
			case "group has no path":
				group := cr.Spec.MarkLogicGroups[0].DeepCopy()
				group.Name = "other"
				group.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, PathBasedRouting: boolPtr(true), AppServers: []marklogicv1.AppServers{{Port: 8030}}}
				cr.Spec.MarkLogicGroups = append(cr.Spec.MarkLogicGroups, group)
			default:
				if name == "direct" {
					other.Path = "/team"
				}
				proxy.PathBasedRouting = boolPtr(name == "path")
				proxy.AppServers = append(proxy.AppServers, other)
			}
			if err := validateHAProxySpec(cr); err == nil || !strings.Contains(strings.ToLower(err.Error()), "path") {
				t.Fatalf("expected an actionable path error, got %v", err)
			}
		})
	}
}

func TestAllDirectGroupsDoNotBindAnUnusedPathPort(t *testing.T) {
	cr := handlerHarness(t, withHAProxy(true)).context().MarklogicCluster
	proxy := cr.Spec.HAProxy
	proxy.FrontendPort = 18000
	proxy.PathBasedRouting = boolPtr(true)
	proxy.AppServers = []marklogicv1.AppServers{{Name: "app", Port: 18000, TargetPort: 8000, Path: "/team"}}
	cr.Spec.MarkLogicGroups[0].HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, PathBasedRouting: boolPtr(false)}
	cfg := effectiveHAProxyListeners(cr)
	ports, err := haproxyServicePorts(proxy, cfg)
	if err != nil || cfg.IsPathBased || len(ports) != 1 || ports[0].Name != "app" || ports[0].Port != 18000 {
		t.Fatalf("spurious bind or missing direct port: ports=%v err=%v", ports, err)
	}
	front := generateFrontendConfig(cr, cfg)
	if strings.Count(front, "bind :18000 ") != 1 || strings.Contains(front, "marklogic-pathbased-frontend") {
		t.Fatalf("unused path listener: %s", front)
	}
}

func TestEquivalentPrefixesKeepEachGroupExactlyOnce(t *testing.T) {
	cr := handlerHarness(t, withHAProxy(true)).context().MarklogicCluster
	proxy := cr.Spec.HAProxy
	proxy.PathBasedRouting = boolPtr(true)
	proxy.FrontendPort = 8080
	proxy.AppServers = []marklogicv1.AppServers{{Port: 8000, Path: "/team"}, {Port: 8000, Path: "/team/"}}
	other := cr.Spec.MarkLogicGroups[0].DeepCopy()
	other.Name = "other"
	cr.Spec.MarkLogicGroups = append(cr.Spec.MarkLogicGroups, other)
	cfg := effectiveHAProxyListeners(cr)
	rules, err := ingressRules(proxy, cfg)
	if err != nil || len(rules) != 1 || len(cfg.BackendConfigMap) != 1 {
		t.Fatalf("expected one equivalent route: rules=%v err=%v", rules, err)
	}
	for _, endpoints := range cfg.BackendConfigMap {
		if len(endpoints) != 2 || endpoints[0].GroupName == endpoints[1].GroupName {
			t.Fatalf("duplicate or dropped backend group: %+v", endpoints)
		}
	}
}

func TestIngressAdditionalHostsRespectHostPathTypeAndNamedPort(t *testing.T) {
	cr := handlerHarness(t, withHAProxy(true)).context().MarklogicCluster
	proxy := cr.Spec.HAProxy
	proxy.AppServers = []marklogicv1.AppServers{{Name: "app", Port: 18000, TargetPort: 8000, Path: "/team"}}
	proxy.PathBasedRouting = boolPtr(false)
	proxy.Ingress.Host = "public.example.test"
	additional := func(host string, kind networkingv1.PathType, port string) networkingv1.IngressRule {
		var rule networkingv1.IngressRule
		rule.Host = host
		rule.HTTP = &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{
			Path: "/team/", PathType: &kind, Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
				Name: "marklogic-haproxy", Port: networkingv1.ServiceBackendPort{Name: port},
			}},
		}}}
		return rule
	}
	proxy.Ingress.AdditionalHosts = []networkingv1.IngressRule{
		additional(proxy.Ingress.Host, networkingv1.PathTypePrefix, "app"),
		additional(proxy.Ingress.Host, networkingv1.PathTypeExact, "other"),
		additional("other.example.test", networkingv1.PathTypePrefix, "other"),
	}
	rules, err := ingressRules(proxy, effectiveHAProxyListeners(cr))
	if err != nil || len(rules) != 4 || !reflect.DeepEqual(rules[1:], proxy.Ingress.AdditionalHosts) {
		t.Fatalf("unambiguous additional hosts changed: rules=%v err=%v", rules, err)
	}
	proxy.Ingress.AdditionalHosts[0].HTTP.Paths[0].Backend.Service.Port.Name = "other"
	if err := validateHAProxySpec(cr); err == nil {
		t.Fatal("same host and prefix cannot select another service port")
	}
}

func TestIngressRejectsMissingEffectiveRoute(t *testing.T) {
	for _, tc := range []struct {
		name   string
		path   bool
		server marklogicv1.AppServers
	}{
		{"missing direct port", false, marklogicv1.AppServers{Port: 8100, Path: "/other"}},
		{"wrong direct target", false, marklogicv1.AppServers{Port: 8000, TargetPort: 8100}},
		{"wrong path target", true, marklogicv1.AppServers{Port: 8000, TargetPort: 8100, Path: "/console"}},
		{"wrong path", true, marklogicv1.AppServers{Port: 8000, Path: "/other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := handlerHarness(t, withHAProxy(true))
			cc := h.context()
			cr := cc.MarklogicCluster
			checkNetworkStep(t, cc.ReconcileIngress())
			read := func() string {
				ing := &networkingv1.Ingress{}
				if err := h.c.Get(cc.Ctx, client.ObjectKeyFromObject(cr), ing); err != nil {
					t.Fatal(err)
				}
				return ing.ResourceVersion
			}
			version := read()
			cr.Spec.HAProxy.Ingress.Host = "changed.example.test"
			cr.Spec.MarkLogicGroups[0].HAProxy = &marklogicv1.HAProxyGroup{
				Enabled: true, PathBasedRouting: boolPtr(tc.path), AppServers: []marklogicv1.AppServers{tc.server},
			}
			if err := validateHAProxySpec(cr); err == nil || !strings.Contains(err.Error(), "spec.haproxy.appServers[0]") {
				t.Errorf("missing preflight error for the affected app: %v", err)
			}
			if step := cc.ReconcileIngress(); !step.Completed() {
				t.Error("expected to reject an unresolved Ingress backend")
			} else if _, err := step.Output(); err == nil {
				t.Error("missing ingress routing error")
			}
			if read() != version {
				t.Error("overwrote the last valid Ingress")
			}
			cr.Spec.HAProxy.Ingress.Enabled = false
			if err := validateHAProxySpec(cr); err != nil {
				t.Fatalf("a group-only app is valid without Ingress: %v", err)
			}
		})
	}
}
