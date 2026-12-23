// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	networkingv1 "k8s.io/api/networking/v1"
)

func TestSelectedBackendExcludesQueryConsoleFromHeaderRewrite(t *testing.T) {
	cr := &marklogicv1.MarklogicCluster{
		Spec: marklogicv1.MarklogicClusterSpec{
			HAProxy: &marklogicv1.HAProxy{FrontendPort: 8443},
		},
	}

	config := &HAProxyConfig{
		IsPathBased: true,
		BackendConfigMap: map[string][]BackendConfig{
			"console": {
				{BackendName: "console", Port: 8000, TargetPort: 8000, Path: "/", IsPathBased: true},
			},
			"manage": {
				{BackendName: "manage", Port: 8002, TargetPort: 8002, Path: "/manage", IsPathBased: true},
			},
		},
		FrontEndConfigMap: map[string]FrontEndConfig{},
	}

	generated := generateFrontendConfig(cr, config)
	expectedLines := []string{
		"bind :8443",
		"use_backend manage if { path /manage } || { path_beg /manage/ }",
		"use_backend console if { path_beg / }",
	}
	for _, expected := range expectedLines {
		if !strings.Contains(generated, expected) {
			t.Errorf("expected generated frontend to contain %q, got:\n%s", expected, generated)
		}
	}
	console, manage, found := strings.Cut(generateBackendConfig(cr, config), "backend manage")
	if !found || strings.Contains(console, "replace-path") || strings.Contains(generated, "set-header Host ") {
		t.Fatal("the console must keep its original path and Host")
	}
	for _, header := range []string{"Host marklogic:8443", "Referer http://marklogic:8443"} {
		if strings.Contains(console, "set-header "+header) || !strings.Contains(manage, "set-header "+header) {
			t.Fatalf("incorrect per-backend header rewrite for %s", header)
		}
	}
}

func TestGenerateBackendConfigDoesNotAccumulatePathRules(t *testing.T) {
	config := &HAProxyConfig{BackendConfigMap: map[string][]BackendConfig{
		"a": {{BackendName: "admin", Path: "/admin", IsPathBased: true}},
		"b": {{BackendName: "manage", Path: "/manage", IsPathBased: true}},
		"c": {{BackendName: "direct"}},
	}}
	generated := generateBackendConfig(&marklogicv1.MarklogicCluster{}, config)
	if strings.Count(generated, "http-request replace-path") != 2 {
		t.Fatalf("path rewrite rules leaked across backends:\n%s", generated)
	}
	for _, path := range []string{"/admin", "/manage"} {
		if strings.Count(generated, "http-request replace-path "+path) != 1 {
			t.Errorf("expected exactly one path rewrite for %s", path)
		}
	}
}

func multiPathCluster(t *testing.T) *marklogicv1.MarklogicCluster {
	cr := newReloadHarness(t).cc.MarklogicCluster.DeepCopy()
	*cr.Spec.HAProxy.PathBasedRouting = true
	cr.Spec.HAProxy.FrontendPort = 8080
	cr.Spec.HAProxy.AppServers = []marklogicv1.AppServers{{Port: 8000, Path: "/console"}, {Port: 8081, TargetPort: 8000, Path: "/other"}, {Port: 8002, Path: "/manage"}}
	return cr
}

func TestHAProxyMultiplePathsUseSelectedBackendHeader(t *testing.T) {
	cr := multiPathCluster(t)
	for i := 0; i < 2; i++ {
		cfg := render(cr)
		frontend, _, _ := strings.Cut(cfg, "\nbackend ")
		if strings.Contains(frontend, "set-header X-ML-QC-Path") || !strings.Contains(frontend, "del-header X-ML-QC-Path") || !strings.Contains(frontend, "set-header X-ML-MNG-Path /manage") {
			t.Fatal("ambiguous path leaked across routes or unique cross-application path lost")
		}
		for _, path := range []string{"/console", "/other"} {
			if strings.Count(cfg, "http-request set-header X-ML-QC-Path "+path+"\n  http-request replace-path "+path) != 1 {
				t.Fatalf("missing path-specific header for %s", path)
			}
		}
		apps := cr.Spec.HAProxy.AppServers
		apps[0], apps[1] = apps[1], apps[0]
	}
}

func nestedPathCluster(t *testing.T) *marklogicv1.MarklogicCluster {
	t.Helper()
	cr := multiPathCluster(t)
	cr.Spec.HAProxy.AppServers = []marklogicv1.AppServers{
		{Port: 8000, Path: "/team"},
		{Port: 8081, TargetPort: 8000, Path: "/team/a"},
		{Port: 8082, TargetPort: 8000, Path: "/teama"},
		{Port: 8083, TargetPort: 8000, Path: "/team/~user"},
	}
	return cr
}

func TestNestedRoutesKeepDistinctBackendsAndPreferSpecificPaths(t *testing.T) {
	cr := nestedPathCluster(t)
	for i := 0; i < 2; i++ {
		cfg := render(cr)
		for _, app := range cr.Spec.HAProxy.AppServers {
			if strings.Count(cfg, "http-request set-header X-ML-QC-Path "+app.Path+"\n") != 1 {
				t.Errorf("expected a distinct backend for %s", app.Path)
			}
		}
		if strings.Index(cfg, "if { path /team/a }") >= strings.Index(cfg, "if { path /team }") {
			t.Error("parent route shadows child route")
		}
		apps := cr.Spec.HAProxy.AppServers
		apps[1], apps[2] = apps[2], apps[1]
	}
}

// Drive the generated frontend and backends through a real HAProxy process.
// Replace only the listener and Kubernetes endpoints with local test addresses.
func testNestedPathTraffic(t *testing.T, binary string, root bool) {
	cr := nestedPathCluster(t)
	// Declare subtrees without a trailing slash. The literal group path
	// below must stay distinct even when it is published on another host.
	cr.Spec.HAProxy.AppServers = append(cr.Spec.HAProxy.AppServers, marklogicv1.AppServers{Port: 8002, Path: "/team/manage"})
	if root {
		cr.Spec.HAProxy.AppServers = append(cr.Spec.HAProxy.AppServers, marklogicv1.AppServers{Port: 8084, TargetPort: 8000, Path: "/"})
	}
	// Only the group enables path routing. Exercise the listener selected
	// for each public Ingress path instead of assuming a cluster default.
	cr.Spec.HAProxy.PathBasedRouting = boolPtr(false)
	cr.Spec.HAProxy.Ingress.Enabled = true
	for _, group := range cr.Spec.MarkLogicGroups {
		group.Replicas = new(int32)
		group.HAProxy = &marklogicv1.HAProxyGroup{Enabled: true, PathBasedRouting: boolPtr(true)}
	}
	other := cr.Spec.MarkLogicGroups[0].DeepCopy()
	other.Name = "other"
	other.HAProxy.AppServers = []marklogicv1.AppServers{{Port: 18050, TargetPort: 8000, Path: "/team/internal/"}}
	cr.Spec.MarkLogicGroups = append(cr.Spec.MarkLogicGroups, other)
	// Explicitly publishing the child on a second host must not
	// redirect requests that the primary host previously sent to /team.
	kind := networkingv1.PathTypePrefix
	var extra networkingv1.IngressRule
	extra.Host = "extra.example.test"
	extra.HTTP = &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{
		Path: "/team/internal/", PathType: &kind,
		Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
			Name: "marklogic-haproxy", Port: networkingv1.ServiceBackendPort{Number: cr.Spec.HAProxy.FrontendPort},
		}},
	}}}
	cr.Spec.HAProxy.Ingress.AdditionalHosts = []networkingv1.IngressRule{extra}
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Seen-Host", r.Host)
		w.Header().Set("Seen-Referer", r.Referer())
		fmt.Fprintf(w, "%s %s", r.Header.Get("X-ML-QC-Path"), r.URL.RequestURI())
	}))
	defer echo.Close()
	dir := t.TempDir()
	socket := filepath.Join(dir, "proxy.sock")
	config := generateHAProxyConfig(t.Context(), cr)
	rules, err := ingressRules(cr.Spec.HAProxy, config)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range rules {
		if port := rule.HTTP.Paths[0].Backend.Service.Port.Number; port != cr.Spec.HAProxy.FrontendPort {
			t.Fatalf("Ingress selected port %d instead of the path listener", port)
		}
	}
	bind := fmt.Sprintf("bind :%d", cr.Spec.HAProxy.FrontendPort)
	frontend := strings.Replace(generateFrontendConfig(cr, config), bind, "bind "+socket, 1)
	backends := strings.ReplaceAll(generateBackendConfig(cr, config), "default-server check", "server echo "+echo.Listener.Addr().String())
	file := filepath.Join(dir, "proxy.cfg")
	cfg := "defaults\n  timeout connect 1s\n  timeout client 5s\n  timeout server 5s\n" + frontend + "\n" + backends
	if err := os.WriteFile(file, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-db", "-f", file)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
			if err == nil || ctx.Err() != nil {
				return conn, err
			}
			time.Sleep(20 * time.Millisecond)
		}
	}}
	defer transport.CloseIdleConnections()
	client := http.Client{Transport: transport, Timeout: 5 * time.Second}
	check := func(path, expected string, status int, console bool) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://proxy"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-ML-QC-Path", "/untrusted")
		req.Header.Set("Referer", "https://proxy/origin")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != status || status == 200 && string(body) != expected {
			t.Fatalf("path %s got %d %q, err=%v", path, resp.StatusCode, body, err)
		}
		if status == 200 {
			host, ref := "marklogic:8080", "http://marklogic:8080"
			if console {
				host, ref = "proxy", "https://proxy/origin"
			}
			if resp.Header.Get("Seen-Host") != host || resp.Header.Get("Seen-Referer") != ref {
				t.Fatalf("path %s got incorrect Host or Referer: %v", path, resp.Header)
			}
		}
	}
	for _, prefix := range []string{"/team", "/team/a", "/teama", "/team/~user"} {
		check(prefix, prefix+" /", 200, true)
		check(prefix+"/", prefix+" /", 200, true)
		check(prefix+"/v1/eval?q=1", prefix+" /v1/eval?q=1", 200, true)
	}
	check("/team/manage/child?q=1", " /child?q=1", 200, false)
	check("/team/internal", "/team /internal", 200, true)
	check("/team/internal/child?q=1", "/team /internal/child?q=1", 200, true)
	check("/team/internal/", "/team/internal/ /", 200, true)
	if root {
		check("/", "/ /", 200, true)
		check("/child?q=1", "/ /child?q=1", 200, true)
		check("/teamx", "/ /teamx", 200, true)
	} else {
		check("/teamx", "", 503, false)
	}
}
