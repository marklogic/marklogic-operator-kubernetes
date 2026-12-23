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
		{"/team", "/team/"}, {"/team/", "/team"}, {"/team/", "/team/"}, {"/", "/"},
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
			if got := rules[0].HTTP.Paths[0].Path; got != tc.public {
				t.Fatalf("Ingress path = %q, want %q", got, tc.public)
			}
			front := generateFrontendConfig(cr, cfg)
			if tc.group == "/" {
				if !strings.Contains(front, "if { path_beg / }") {
					t.Fatalf("missing root listener: %s", front)
				}
			} else if !strings.Contains(front, "if { path "+tc.group+" }") {
				t.Fatalf("group listener path changed: %s", front)
			}
			if proxy.AppServers[0].Path != tc.public || cr.Spec.MarkLogicGroups[0].HAProxy.AppServers[0].Path != tc.group {
				t.Fatal("building routes changed the input")
			}
		})
	}
}

func TestIngressKeepsDirectMatchAheadOfTrailingSlashAlias(t *testing.T) {
	for _, tc := range []struct {
		public, group      string
		preferPath, direct bool
		want               int32
	}{
		{"/team/", "/team", true, true, 18000},
		{"/team", "/team/", true, true, 18000},
		{"/team/", "/team/", true, true, 8080},
		{"/team/", "/team/", false, true, 18000},
		{"/team/", "/team", true, false, 8080},
	} {
		t.Run(fmt.Sprintf("public=%s group=%s preferPath=%t direct=%t", tc.public, tc.group, tc.preferPath, tc.direct), func(t *testing.T) {
			cr := handlerHarness(t, withHAProxy(true)).context().MarklogicCluster
			proxy := cr.Spec.HAProxy
			proxy.FrontendPort = 8080
			proxy.PathBasedRouting = boolPtr(tc.preferPath)
			proxy.AppServers = []marklogicv1.AppServers{{Name: "app", Port: 18000, TargetPort: 8000, Path: tc.public}}
			a := cr.Spec.MarkLogicGroups[0]
			a.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, PathBasedRouting: boolPtr(true), AppServers: []marklogicv1.AppServers{{Port: 8000, Path: tc.group}}}
			b := a.DeepCopy()
			b.Name = "other"
			b.HAProxy.AppServers = []marklogicv1.AppServers{{Port: 8030, Path: "/team/b"}}
			cr.Spec.MarkLogicGroups = []*marklogicv1.MarklogicGroups{a, b}
			if tc.direct {
				c := a.DeepCopy()
				c.Name = "direct"
				c.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, PathBasedRouting: boolPtr(false)}
				cr.Spec.MarkLogicGroups = append(cr.Spec.MarkLogicGroups, c)
			}
			for range 2 {
				cfg := effectiveHAProxyListeners(cr)
				rules, err := ingressRules(proxy, cfg)
				if err != nil || len(rules) != 1 || rules[0].HTTP.Paths[0].Backend.Service.Port.Number != tc.want {
					t.Fatalf("wrong Ingress target, want port %d: rules=%v err=%v", tc.want, rules, err)
				}
				groups := cr.Spec.MarkLogicGroups
				groups[0], groups[len(groups)-1] = groups[len(groups)-1], groups[0]
			}
		})
	}
}

func TestIngressKeepsGroupOnlyTrailingPathsWithinTheirOriginalMatch(t *testing.T) {
	for _, tc := range []struct {
		name, parent, child string
		explicit, disabled  bool
	}{
		{"group-only child", "/team", "/team/b/", false, false},
		{"under root", "/", "/team/b/", false, false},
		{"public child", "/team", "/team/b/", true, false},
		{"ordinary child", "/team", "/team/b", false, false},
		{"adjacent prefixes", "/team", "/teamx/b/", false, false},
		{"Ingress management disabled", "/team", "/team/b/", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr := handlerHarness(t, withHAProxy(true)).context().MarklogicCluster
			proxy := cr.Spec.HAProxy
			proxy.Ingress.Enabled = !tc.disabled
			proxy.PathBasedRouting = boolPtr(true)
			proxy.FrontendPort = 8080
			parent := marklogicv1.AppServers{Port: 8000, Path: tc.parent}
			child := marklogicv1.AppServers{Port: 8030, Path: tc.child}
			proxy.AppServers = []marklogicv1.AppServers{parent}
			if tc.explicit {
				proxy.AppServers = append(proxy.AppServers, child)
			}
			a := cr.Spec.MarkLogicGroups[0]
			a.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, AppServers: []marklogicv1.AppServers{parent}}
			b := a.DeepCopy()
			b.Name = "other"
			b.HAProxy.AppServers = []marklogicv1.AppServers{child}
			cr.Spec.MarkLogicGroups = []*marklogicv1.MarklogicGroups{a, b}
			if err := validateHAProxySpec(cr); err != nil {
				t.Fatal(err)
			}
			cfg := effectiveHAProxyListeners(cr)
			want := tc.child
			if front := generateFrontendConfig(cr, cfg); !strings.Contains(front, "if { path "+want+" }") {
				t.Fatalf("unexpected path matcher, want %q: %s", want, front)
			}
		})
	}
}

func TestIngressKeepsDistinctGroupPoolsAcrossTrailingSlashAliases(t *testing.T) {
	for _, public := range []string{"/team", "/team/", "both"} {
		cr := handlerHarness(t, withHAProxy(true)).context().MarklogicCluster
		proxy := cr.Spec.HAProxy
		proxy.Ingress.Enabled = true
		proxy.PathBasedRouting = boolPtr(true)
		proxy.AppServers = []marklogicv1.AppServers{{Port: 8000, Path: public}}
		if public == "both" {
			proxy.AppServers = []marklogicv1.AppServers{{Port: 8000, Path: "/team"}, {Port: 8000, Path: "/team/"}}
		}
		a := cr.Spec.MarkLogicGroups[0]
		a.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, AppServers: []marklogicv1.AppServers{{Port: 8000, Path: "/team"}}}
		b := a.DeepCopy()
		b.Name = "other"
		b.HAProxy.AppServers[0].Path = "/team/"
		cr.Spec.MarkLogicGroups = []*marklogicv1.MarklogicGroups{a, b}
		for range 2 {
			cfg := effectiveHAProxyListeners(cr)
			if len(cfg.BackendConfigMap) != 2 {
				t.Fatalf("public %s merged previously distinct pools: %v", public, cfg.BackendConfigMap)
			}
			for _, pool := range cfg.BackendConfigMap {
				if len(pool) != 1 || pool[0].Path != map[string]string{a.Name: "/team", b.Name: "/team/"}[pool[0].GroupName] {
					t.Fatalf("public %s changed group selection: %v", public, pool)
				}
			}
			cr.Spec.MarkLogicGroups = []*marklogicv1.MarklogicGroups{b, a}
		}
	}
}

func TestAdditionalHostsKeepLiteralGroupPaths(t *testing.T) {
	for _, tc := range []struct {
		name, service, port string
		number              int32
		kind                networkingv1.PathType
	}{
		{"frontend name", "marklogic-haproxy", "frontend", 0, networkingv1.PathTypePrefix},
		{"frontend number", "marklogic-haproxy", "", 8080, networkingv1.PathTypePrefix},
		{"direct port", "marklogic-haproxy", "", 18000, networkingv1.PathTypePrefix},
		{"unrelated service", "unrelated", "frontend", 0, networkingv1.PathTypePrefix},
		{"exact parent", "marklogic-haproxy", "frontend", 0, networkingv1.PathTypeExact},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr := handlerHarness(t, withHAProxy(true)).context().MarklogicCluster
			p := cr.Spec.HAProxy
			p.PathBasedRouting = boolPtr(false)
			p.FrontendPort = 8080
			p.AppServers = []marklogicv1.AppServers{{Port: 18000, Path: "/team"}}
			p.Ingress.Enabled = true
			var rule networkingv1.IngressRule
			rule.Host = "additional.example.test"
			rule.HTTP = &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{
				Path: "/team/", PathType: &tc.kind, Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
					Name: tc.service, Port: networkingv1.ServiceBackendPort{Name: tc.port, Number: tc.number},
				}},
			}}}
			p.Ingress.AdditionalHosts = []networkingv1.IngressRule{rule}
			a := cr.Spec.MarkLogicGroups[0]
			a.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true}
			b := a.DeepCopy()
			b.Name = "other"
			b.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, PathBasedRouting: boolPtr(true),
				AppServers: []marklogicv1.AppServers{{Port: 8030, Path: "/team/b/"}}}
			cr.Spec.MarkLogicGroups = []*marklogicv1.MarklogicGroups{a, b}
			cfg := effectiveHAProxyListeners(cr)
			rules, err := ingressRules(p, cfg)
			if err != nil || len(rules) != 2 || rules[0].HTTP.Paths[0].Backend.Service.Port.Number != 18000 {
				t.Fatalf("unexpected primary rule: %v err=%v", rules, err)
			}
			front := generateFrontendConfig(cr, cfg)
			if !strings.Contains(front, "if { path /team/b/ }") ||
				strings.Contains(front, "if { path /team/b }") {
				t.Fatalf("unexpected group match: %s", front)
			}
		})
	}
}

func TestIngressChangesNeverExpandGroupPathsAcrossHosts(t *testing.T) {
	for _, tc := range []struct {
		name, primary, extra string
		exact, sameHost      bool
	}{
		{"exact descendant", "/else", "/team/b/child", true, false},
		{"exact base", "/else", "/team/b", true, false},
		{"prefix descendant", "/else", "/team/b/child", false, false},
		{"same host descendant", "/else", "/team/b/child", true, true},
		{"ancestor on another host", "/team", "/team/b/", false, false},
		{"ancestor and alias on another host", "/team", "/team/b", false, false},
		{"public child", "/else", "/team/b/", false, false},
		{"public child on same host", "/team", "/team/b/", false, true},
		{"unlisted child keeps direct service target", "/else", "/other", false, false},
		{"published child and extra exact descendant", "/team/b/", "/team/b/child", true, false},
		{"published child and extra descendant", "/team/b/", "/team/b/child", false, false},
		{"adjacent exact", "/team/b/", "/team/beta/child", true, false},
		{"adjacent prefix", "/team/b/", "/teams", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr := handlerHarness(t, withHAProxy(true)).context().MarklogicCluster
			p := cr.Spec.HAProxy
			p.PathBasedRouting = boolPtr(true)
			p.FrontendPort = 8080
			p.Ingress.Enabled = true
			p.Ingress.Host = "primary.example.test"
			p.AppServers = []marklogicv1.AppServers{{Port: 8000, Path: tc.primary}}
			if tc.primary == "/team/b/" {
				p.AppServers[0].Port = 8030
			}
			a := cr.Spec.MarkLogicGroups[0]
			a.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, AppServers: []marklogicv1.AppServers{{Port: 8000, Path: "/team"}, {Port: 8000, Path: "/else"}}}
			b := a.DeepCopy()
			b.Name = "other"
			b.HAProxy.AppServers = []marklogicv1.AppServers{{Port: 8030, Path: "/team/b/"}}
			cr.Spec.MarkLogicGroups = []*marklogicv1.MarklogicGroups{a, b}
			var rule networkingv1.IngressRule
			rule.Host = "extra.example.test"
			if tc.sameHost {
				rule.Host = p.Ingress.Host
			}
			kind := networkingv1.PathTypePrefix
			if tc.exact {
				kind = networkingv1.PathTypeExact
			}
			for _, port := range []networkingv1.ServiceBackendPort{{Name: "frontend"}, {Number: 8080}} {
				rule.HTTP = &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{
					Path: tc.extra, PathType: &kind, Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "marklogic-haproxy", Port: port}},
				}}}
				p.Ingress.AdditionalHosts = []networkingv1.IngressRule{rule}
				cfg := effectiveHAProxyListeners(cr)
				rules, err := ingressRules(p, cfg)
				if err != nil || len(rules) != 2 || !reflect.DeepEqual(rules[1], rule) {
					t.Fatalf("additional rule changed: %v err=%v", rules, err)
				}
				front := generateFrontendConfig(cr, cfg)
				if !strings.Contains(front, "if { path /team/b/ }") ||
					strings.Contains(front, "if { path /team/b }") {
					t.Fatalf("wrong path selection with %v: %s", port, front)
				}
				cr.Spec.MarkLogicGroups = []*marklogicv1.MarklogicGroups{b, a}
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

func TestPathListenersValidateEveryGroupBeforePooling(t *testing.T) {
	for _, order := range []string{"root first", "empty first", "same group", "same group empty first", "inherited empty path"} {
		for _, ingress := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/ingress=%t", order, ingress), func(t *testing.T) {
				cr := handlerHarness(t, withHAProxy(true)).context().MarklogicCluster
				proxy := cr.Spec.HAProxy
				root := marklogicv1.AppServers{Name: "app", Port: 18000, TargetPort: 8000, Path: "/"}
				missing := marklogicv1.AppServers{Name: "other", Port: 8000}
				proxy.PathBasedRouting = boolPtr(true)
				proxy.AppServers = []marklogicv1.AppServers{root}
				proxy.Ingress.Enabled = ingress
				a := cr.Spec.MarkLogicGroups[0]
				b := a.DeepCopy()
				b.Name = "other"
				a.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true}
				b.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, AppServers: []marklogicv1.AppServers{missing}}
				cr.Spec.MarkLogicGroups = []*marklogicv1.MarklogicGroups{a, b}
				switch order {
				case "empty first":
					cr.Spec.MarkLogicGroups[0], cr.Spec.MarkLogicGroups[1] = b, a
				case "same group":
					b.HAProxy.AppServers = []marklogicv1.AppServers{root, missing}
				case "same group empty first":
					b.HAProxy.AppServers = []marklogicv1.AppServers{missing, root}
				case "inherited empty path":
					proxy.AppServers = []marklogicv1.AppServers{missing}
					a.HAProxy.AppServers = []marklogicv1.AppServers{root}
					b.HAProxy.AppServers = nil
				}
				if err := validateHAProxySpec(cr); err == nil || !strings.Contains(err.Error(), "path") || !strings.Contains(err.Error(), "other") {
					t.Fatalf("missing path was pooled with the root listener: %v", err)
				}
				config := effectiveHAProxyListeners(cr)
				if _, err := ingressRules(proxy, config); err == nil {
					t.Fatal("an invalid listener produced Ingress rules")
				}
				if _, err := haproxyServicePorts(proxy, config); err == nil {
					t.Fatal("an invalid listener produced Service ports")
				}
			})
		}
	}
}

func TestPathListenersKeepExplicitPoolsAndDirectPorts(t *testing.T) {
	cr := handlerHarness(t, withHAProxy(true)).context().MarklogicCluster
	proxy := cr.Spec.HAProxy
	proxy.FrontendPort = 8080
	root := marklogicv1.AppServers{Name: "app", Port: 18000, TargetPort: 8000, Path: "/"}
	proxy.AppServers = []marklogicv1.AppServers{root}
	proxy.PathBasedRouting = boolPtr(true)
	a := cr.Spec.MarkLogicGroups[0]
	a.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true}
	b := a.DeepCopy()
	b.Name = "other"
	b.HAProxy.AppServers = []marklogicv1.AppServers{root, root}
	cr.Spec.MarkLogicGroups = []*marklogicv1.MarklogicGroups{a, b}
	if err := validateHAProxySpec(cr); err != nil {
		t.Fatal(err)
	}
	config := effectiveHAProxyListeners(cr)
	if len(config.BackendConfigMap) != 1 || len(config.BackendConfigMap["8000--path"]) != 2 {
		t.Fatalf("expected a single root pool with both groups exactly once: %v", config.BackendConfigMap)
	}
	b.HAProxy.AppServers = []marklogicv1.AppServers{{Name: "direct", Port: 8000}}
	b.HAProxy.PathBasedRouting = boolPtr(false)
	if err := validateHAProxySpec(cr); err != nil {
		t.Fatalf("direct listener does not need a path: %v", err)
	}
	b.HAProxy.PathBasedRouting = boolPtr(true)
	b.HAProxy.Enabled = false
	if err := validateHAProxySpec(cr); err != nil {
		t.Fatalf("disabled listener should not contribute a path: %v", err)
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

func TestEquivalentIngressPrefixesKeepEachGroupOncePerLiteralPath(t *testing.T) {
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
	if err != nil || len(rules) != 1 || len(cfg.BackendConfigMap) != 2 {
		t.Fatalf("expected one Ingress prefix and two literal paths: rules=%v backends=%v err=%v", rules, cfg.BackendConfigMap, err)
	}
	for _, path := range []string{"/team", "/team/"} {
		endpoints := cfg.BackendConfigMap[pathListenerKey(8000, path)]
		if len(endpoints) != 2 || endpoints[0].GroupName == endpoints[1].GroupName || endpoints[0].Path != path || endpoints[1].Path != path {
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
