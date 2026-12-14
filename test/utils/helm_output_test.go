// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestHelmGrafanaFixtureRBAC(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "e2e", "data", "grafana.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		RBAC           struct{ Namespaced bool }
		ServiceAccount struct{ Name string }
	}
	if err := yaml.Unmarshal(data, &values); err != nil {
		t.Fatal(err)
	}
	if !values.RBAC.Namespaced || values.ServiceAccount.Name != "grafana-logging-test" {
		t.Fatal("Grafana must use namespace-scoped RBAC and a dedicated service account")
	}
}

// Run in a separate test process so the check never redirects the parent
// runner's stdout/stderr while other tests are writing their events.
func TestHelmHelpersKeepTestOutputClean(t *testing.T) {
	const child = "ML_TEST_HELM_OUTPUT_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHelmHelpersKeepTestOutputClean$")
		cmd.Dir = t.TempDir()
		data := filepath.Join(cmd.Dir, "test", "e2e", "data")
		if err := os.MkdirAll(data, 0700); err != nil {
			t.Fatal(err)
		}
		for _, values := range []string{"loki.yaml", "grafana.yaml"} {
			if err := os.WriteFile(filepath.Join(data, values), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("isolated Helm check failed: %v\n%s", err, out)
		}
		return
	}

	dir := t.TempDir()
	t.Setenv("PATH", dir)
	const fake = `#!/bin/sh
printf '%s' 'fake-private-stdout'
printf '%s' 'fake-private-stderr' >&2
case "$1 $2" in
  "repo add") exit 0 ;;
  "install loki"|"install grafana")
    case " $* " in *" --create-namespace "*) exit 43 ;; esac
    case "$*" in *" -f test/e2e/data/$2.yaml") exit 0 ;; *) exit 44 ;; esac ;;
  *) exit 42 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "helm"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	capture, err := os.CreateTemp(dir, "helm-output")
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	stdout, stderr := os.Stdout, os.Stderr
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	os.Stdout, os.Stderr = capture, capture
	if err := AddHelmRepo("grafana", "https://example.invalid/charts"); err != nil {
		t.Fatal(err)
	}
	if err := InstallHelmChart("loki", "grafana/loki", "loki", "6.6.5", "loki.yaml"); err != nil {
		t.Fatal(err)
	}
	if err := InstallHelmChart("grafana", "grafana/grafana", "grafana", "8.3.2", "grafana.yaml"); err != nil {
		t.Fatal(err)
	}
	if err := InstallHelmChart("fail", "fake-private-chart", "test", "0"); err == nil ||
		!strings.Contains(err.Error(), "exit status 42") || strings.Contains(err.Error(), "fake-private") {
		t.Fatal("Helm failure was hidden or included the command or chart output")
	}
	info, err := capture.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 {
		t.Fatalf("Helm helpers wrote %d bytes directly to stdout/stderr", info.Size())
	}
}

func TestHelmRepoErrorKeepsOnlyConnectivityReason(t *testing.T) {
	exit := errors.New("exit status 1")
	for _, reason := range []string{"cannot be reached", "no such host", "socket is not connected", "i/o timeout", "invalid chart"} {
		output := []byte("fake-private-credential: " + reason)
		got := helmRepoError(3, exit, output)
		if errors.Is(got, ErrHelmRepoUnavailable) != (reason != "invalid chart") ||
			!errors.Is(got, exit) || strings.Contains(got.Error(), "fake-private") {
			t.Errorf("did not safely classify Helm failure %q", reason)
		}
	}
}
