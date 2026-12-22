// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GehirnInc/crypt"
	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/internal/testhaproxy"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/haproxyreload"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// clusterWithStatsAuth builds a cluster whose HAProxy requires authentication for the stats page.
func clusterWithStatsAuth(t *testing.T, username, password string) *marklogicv1.MarklogicCluster {
	t.Helper()
	cr := newReloadHarness(t).cc.MarklogicCluster.DeepCopy()
	cr.UID = "cluster-uid-1"
	cr.Spec.HAProxy.Stats = marklogicv1.Stats{
		Enabled: true, Port: 1024,
		Auth: marklogicv1.StatsAuth{Enabled: true, Username: username, Password: password},
	}
	return cr
}

func render(cr *marklogicv1.MarklogicCluster) string {
	return generateHAProxyConfigMapData(context.Background(), cr)["haproxy.cfg"]
}

func TestStatsPasswordNeverAppearsInTheConfiguration(t *testing.T) {
	const password = "S3cret pass$word'\"!"
	cfg := render(clusterWithStatsAuth(t, "admin", password))
	for _, leaked := range []string{password, "S3cret", "stats auth"} {
		if strings.Contains(cfg, leaked) {
			t.Fatalf("the rendered configuration (which ends up in ConfigMaps and pods) contains %q:\n%s", leaked, cfg)
		}
	}
	for _, want := range []string{"userlist stats-users", "user admin password '$6$", "http_auth(stats-users)", `realm "HAProxy Statistics"`} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("configuration is missing %q:\n%s", want, cfg)
		}
	}
}

func TestStatsHashVerifiesTheOriginalPassword(t *testing.T) {
	for _, password := range []string{"admin", "with space", "p@$$w0rd'\"\\", "line\nbreak", strings.Repeat("long", 100)} {
		cr := clusterWithStatsAuth(t, "admin", password)
		hash, err := statsPasswordHash(cr)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(hash, "$6$") {
			t.Fatalf("expected SHA-512 crypt, got %q", hash)
		}
		if err := crypt.SHA512.New().Verify(hash, []byte(password)); err != nil {
			t.Fatalf("hash does not verify its password %q: %v", password, err)
		}
		if err := crypt.SHA512.New().Verify(hash, []byte(password+"x")); err == nil {
			t.Fatalf("hash verifies a different password for %q", password)
		}
	}
}

func TestStatsHashIsStableSoReconcilesDoNotReload(t *testing.T) {
	a, b := clusterWithStatsAuth(t, "admin", "secret"), clusterWithStatsAuth(t, "admin", "secret")
	if render(a) != render(b) {
		t.Fatal("the same credentials must render identically, or every reconcile would trigger a reload")
	}
	if render(a) == render(clusterWithStatsAuth(t, "admin", "other")) {
		t.Fatal("a changed password must change the configuration so that it is reloaded")
	}
	other := clusterWithStatsAuth(t, "admin", "secret")
	other.UID = "another-cluster"
	hashA, _ := statsPasswordHash(a)
	hashB, _ := statsPasswordHash(other)
	if hashA == hashB {
		t.Fatal("different clusters must not share a salt")
	}
	byName := clusterWithStatsAuth(t, "admin", "secret")
	byName.UID = ""
	byName.ObjectMeta = metav1.ObjectMeta{Name: "c", Namespace: "n"}
	if h1, _ := statsPasswordHash(byName); h1 == "" {
		t.Fatal("a cluster without a UID (for example in tests) must still hash")
	}
}

func TestStatsCredentialsCannotInjectConfiguration(t *testing.T) {
	// The CR author controls these strings; none of them may add a line to the configuration.
	cfg := render(clusterWithStatsAuth(t, "admin", "x'\n  http-request allow\nbackend evil\n  server s 1.2.3.4:1"))
	for _, injected := range []string{"http-request allow", "backend evil", "1.2.3.4"} {
		if strings.Contains(cfg, injected) {
			t.Fatalf("a password injected %q into the configuration:\n%s", injected, cfg)
		}
	}
	for _, username := range []string{"", "a b", "admin\nhttp-request allow", "ad'min", "adm:in", `ad"min`, "ad$min", strings.Repeat("a", 65)} {
		cr := clusterWithStatsAuth(t, username, "secret")
		if err := validateHAProxyStatsAuth(cr); err == nil {
			t.Fatalf("user name %q must be rejected", username)
		}
		cfg := render(cr)
		if strings.Contains(cfg, "\n  user ") || strings.Contains(cfg, "http-request allow") {
			t.Fatalf("an invalid user name must not reach the configuration (%q):\n%s", username, cfg)
		}
		if !strings.Contains(cfg, "http_auth(stats-users)") {
			t.Fatalf("an invalid user name must leave the page locked, not open (%q)", username)
		}
	}
	for _, username := range []string{"admin", "stats.user", "ops_team-1", "a@example.com"} {
		if err := validateHAProxyStatsAuth(clusterWithStatsAuth(t, username, "secret")); err != nil {
			t.Fatalf("user name %q must be accepted: %v", username, err)
		}
	}
}

func TestStatsAuthValidationOnlyAppliesWhenEnabled(t *testing.T) {
	cr := clusterWithStatsAuth(t, "bad name", "")
	cr.Spec.HAProxy.Stats.Auth.Enabled = false
	if err := validateHAProxyStatsAuth(cr); err != nil {
		t.Fatalf("disabled authentication must not be validated: %v", err)
	}
	if cfg := render(cr); strings.Contains(cfg, "userlist") || strings.Contains(cfg, "http_auth") {
		t.Fatalf("no authentication was requested:\n%s", cfg)
	}
	cr.Spec.HAProxy.Stats.Auth.Enabled, cr.Spec.HAProxy.Stats.Enabled = true, false
	if err := validateHAProxyStatsAuth(cr); err != nil {
		t.Fatalf("a disabled stats page needs no credentials: %v", err)
	}
	if err := validateHAProxyStatsAuth(clusterWithStatsAuth(t, "admin", "")); err == nil ||
		!strings.Contains(err.Error(), "password") {
		t.Fatalf("an empty password is as good as none: %v", err)
	}
}

func TestInvalidStatsCredentialsFailTheReconcileWithAnExplanation(t *testing.T) {
	h := newReloadHarness(t)
	h.updateCluster(t, func(cr *marklogicv1.MarklogicCluster) {
		cr.Spec.HAProxy.Stats = marklogicv1.Stats{
			Enabled: true, Port: 1024, Auth: marklogicv1.StatsAuth{Enabled: true, Username: "bad user", Password: "x"},
		}
	})
	step := h.cc.ReconcileHAProxy()
	if !step.Completed() {
		t.Fatal("invalid credentials must stop the HAProxy reconcile")
	}
	if _, err := step.Output(); err == nil || !strings.Contains(err.Error(), "stats.auth.username") {
		t.Fatalf("the error must say what to fix: %v", err)
	}
	if status := h.status(t); status == nil || status.Phase != "Failed" || !strings.Contains(status.Message, "stats.auth.username") {
		t.Fatalf("the problem must be visible in the CR status: %+v", status)
	}
}

func TestGeneratedHAProxyConfigDoesNotForceDrainingConnectionsToStop(t *testing.T) {
	cr := newReloadHarness(t).cc.MarklogicCluster.DeepCopy()
	for _, tc := range []struct {
		client, server int32
	}{
		{60, 60}, {600, 600}, {3000, 600}, {600, 7200},
	} {
		cr.Spec.HAProxy.Timeout.Client, cr.Spec.HAProxy.Timeout.Server = tc.client, tc.server
		if cfg := render(cr); strings.Contains(cfg, "hard-stop-after") {
			t.Fatalf("timeouts %d/%d must not impose an old-worker lifetime:\n%s", tc.client, tc.server, cfg)
		}
	}
}

func TestGeneratedHAProxyServersKeepTheirAddressesAcrossReload(t *testing.T) {
	cfg := render(newReloadHarness(t).cc.MarklogicCluster.DeepCopy())
	for _, want := range []string{
		"  server-state-file " + haproxyreload.RuntimeDir + "/" + haproxyreload.ServerStateFile + "\n",
		"  load-server-state-from-file global\n",
	} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("configuration must load the saved server state (%q):\n%s", strings.TrimSpace(want), cfg)
		}
	}
	servers := 0
	for _, line := range strings.Split(cfg, "\n") {
		if !strings.Contains(line, " resolvers dns ") {
			continue
		}
		servers++
		// A reloaded worker that starts servers without an address answers 503 until DNS resolves.
		if !strings.Contains(line, " init-addr last,none") {
			t.Fatalf("server must start with the address the previous worker resolved: %s", strings.TrimSpace(line))
		}
	}
	if servers == 0 {
		t.Fatalf("expected backend servers in the generated configuration:\n%s", cfg)
	}
}

func TestGeneratedConfigurationPassesRealHAProxyValidation(t *testing.T) {
	binary := testhaproxy.Binary(t)
	t.Run("nested path traffic", func(t *testing.T) { testNestedPathTraffic(t, binary, false) })
	t.Run("root path traffic", func(t *testing.T) { testNestedPathTraffic(t, binary, true) })
	waiting := newReloadHarness(t).cc.MarklogicCluster.DeepCopy()
	waiting.Spec.MarkLogicGroups[0].Replicas = new(int32)
	waiting.Spec.HAProxy.TcpPorts = &marklogicv1.Tcpports{Enabled: true, Ports: []marklogicv1.TcpPort{{Port: 7997}}}
	for name, cr := range map[string]*marklogicv1.MarklogicCluster{
		"waiting for members":    waiting,
		"multiple console paths": multiPathCluster(t),
		"default":                newReloadHarness(t).cc.MarklogicCluster.DeepCopy(),
		"stats auth enabled":     clusterWithStatsAuth(t, "admin", "p@ss w0rd$x'\""),
		"stats auth, bad name":   clusterWithStatsAuth(t, "bad name", "x"),
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "haproxy.cfg")
			if err := os.WriteFile(file, []byte(render(cr)), 0600); err != nil {
				t.Fatal(err)
			}
			if output, err := exec.Command(binary, "-c", "-f", file).CombinedOutput(); err != nil {
				t.Fatalf("HAProxy rejects the generated configuration: %v\n%s\n--- configuration:\n%s", err, output, render(cr))
			}
		})
	}
}
