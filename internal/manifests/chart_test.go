// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package manifests

import (
	"bytes"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
)

// Helm renders the Deployment first, followed by the manager's RBAC objects.
func renderManager(t *testing.T, wantError string, values ...string) (corev1.Container, *k8syaml.YAMLOrJSONDecoder) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("local chart rendering requires Helm")
	}
	args := []string{"template", "operator", "../../charts/marklogic-operator-kubernetes", "--namespace", "operator-ns",
		"--show-only", "templates/deployment.yaml", "--show-only", "templates/manager-rbac.yaml"}
	cmd := exec.Command("helm", append(args, values...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if wantError != "" {
		if err == nil || !strings.Contains(stderr.String(), wantError) {
			t.Fatalf("wanted Helm error containing %q, got %v: %s", wantError, err, stderr.String())
		}
		return corev1.Container{}, nil
	}
	if err != nil {
		t.Fatalf("helm template failed: %v: %s", err, stderr.String())
	}
	decoder := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	return readManager(t, decoder), decoder
}

func readManager(t *testing.T, decoder *k8syaml.YAMLOrJSONDecoder) corev1.Container {
	t.Helper()
	var deployment appsv1.Deployment
	// The Kustomize base includes a Namespace before the Deployment.
	for {
		if err := decoder.Decode(&deployment); err != nil {
			t.Fatal(err)
		}
		if deployment.Kind != "Namespace" {
			break
		}
	}
	if deployment.Kind != "Deployment" {
		t.Fatalf("expected manager Deployment, got %s", deployment.Kind)
	}
	for _, container := range deployment.Spec.Template.Spec.Containers {
		if container.Name == "manager" {
			return container
		}
	}
	t.Fatal("missing manager container")
	return corev1.Container{}
}

func TestManagerResources(t *testing.T) {
	check := func(t *testing.T, resources corev1.ResourceRequirements, limit string) {
		t.Helper()
		requests, limits := resources.Requests, resources.Limits
		if requests.Memory().String() != "64Mi" || limits.Memory().String() != limit ||
			requests.Cpu().String() != "10m" || limits.Cpu().String() != "500m" {
			t.Errorf("manager requests/limits: memory %s/%s, CPU %s/%s, want memory 64Mi/%s, CPU 10m/500m",
				requests.Memory(), limits.Memory(), requests.Cpu(), limits.Cpu(), limit)
		}
	}
	t.Run("KustomizeBase", func(t *testing.T) {
		base := repoFile(t, "config", "manager", "manager.yaml")
		decoder := k8syaml.NewYAMLOrJSONDecoder(strings.NewReader(base), 4096)
		check(t, readManager(t, decoder).Resources, "512Mi")
	})
	t.Run("Helm", func(t *testing.T) {
		manager, _ := renderManager(t, "")
		check(t, manager.Resources, "512Mi")
	})
	t.Run("HelmUpgradeOverride", func(t *testing.T) {
		manager, _ := renderManager(t, "", "--is-upgrade", "--set", "controllerManager.manager.resources.limits.memory=1Gi")
		check(t, manager.Resources, "1Gi")
	})
}

func TestStringManagerImageAndReloaderDefault(t *testing.T) {
	const repo = "registry.example:5000/operator"
	var values struct {
		ControllerManager struct {
			Manager struct{ HAProxyReloaderTag string }
		}
	}
	if err := k8syaml.Unmarshal([]byte(repoFile(t, "charts", "marklogic-operator-kubernetes", "values.yaml")), &values); err != nil {
		t.Fatal(err)
	}
	pin := values.ControllerManager.Manager.HAProxyReloaderTag
	if pin == "" {
		t.Fatal("missing default HAProxy reloader tag")
	}
	for _, tc := range []struct {
		tag, override string
		clearPin      bool
	}{
		{tag: "12345"}, {tag: "0"},
		{tag: "12345", clearPin: true}, {tag: "0", clearPin: true},
		{tag: "12345", override: "mirror.example/reloader:pin"},
	} {
		args := []string{"--set", "controllerManager.manager.image.repository=" + repo,
			"--set-string", "controllerManager.manager.image.tag=" + tc.tag}
		if tc.clearPin {
			args = append(args, "--set", "controllerManager.manager.haproxyReloaderTag=")
		}
		if tc.override != "" {
			args = append(args, "--is-upgrade", "--set", "controllerManager.manager.haproxyReloaderImage="+tc.override)
		}
		manager, _ := renderManager(t, "", args...)
		want := repo + ":" + tc.tag
		if manager.Image != want {
			t.Errorf("manager image = %q, want %q", manager.Image, want)
		}
		if tc.override != "" {
			want = tc.override
		} else if !tc.clearPin {
			want = repo + ":" + pin
		}
		if !slices.ContainsFunc(manager.Env, func(env corev1.EnvVar) bool {
			return env.Name == "HAPROXY_RELOADER_IMAGE" && env.Value == want
		}) {
			t.Errorf("missing HAPROXY_RELOADER_IMAGE=%s", want)
		}
	}
}

func TestManagerWatchNamespacesMatchRBAC(t *testing.T) {
	scope := []string{"--set", "scope.type=namespace", "--set", "metrics.secure=false"}
	for _, tc := range []struct {
		watch string
		args  []string
	}{
		{"operator-ns", nil},
		{"prod,0123,on", []string{"--set-string", `scope.watchNamespaces=prod\, 0123\,prod\,on`}},
		{"prod,operator-ns", []string{"--is-upgrade", "--set-string", "scope.watchNamespaces[0]= prod ",
			"--set-string", "scope.watchNamespaces[1]=operator-ns", "--set-string", "scope.watchNamespaces[2]=prod"}},
	} {
		manager, decoder := renderManager(t, "", append(scope, tc.args...)...)
		if !slices.ContainsFunc(manager.Env, func(env corev1.EnvVar) bool {
			return env.Name == "WATCH_NAMESPACE" && env.Value == tc.watch
		}) {
			t.Errorf("missing WATCH_NAMESPACE=%s", tc.watch)
		}
		var actual, expected []string
		for {
			var object metav1.PartialObjectMetadata
			if err := decoder.Decode(&object); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if object.Kind == "Role" || object.Kind == "RoleBinding" {
				actual = append(actual, object.Kind+"/"+object.Namespace)
			}
		}
		namespaces := strings.Split(tc.watch, ",")
		if !slices.Contains(namespaces, "operator-ns") {
			namespaces = append(namespaces, "operator-ns")
		}
		for _, ns := range namespaces {
			expected = append(expected, "Role/"+ns, "RoleBinding/"+ns)
		}
		slices.Sort(actual)
		slices.Sort(expected)
		if !slices.Equal(actual, expected) {
			t.Errorf("manager RBAC = %v, want %v", actual, expected)
		}
	}
}

func TestManagerRejectsInconsistentScope(t *testing.T) {
	renderManager(t, "scope.type", "--set", "scope.type=namespaced")
	renderManager(t, "scope.watchNamespaces", "--set", "scope.watchNamespaces=prod")
	renderManager(t, "metrics.secure", "--set", "scope.type=namespace")
	for _, watch := range []string{"   ", `dev\,`, "bad.ns", strings.Repeat("a", 64), "2026", "false", "{prod,false}"} {
		renderManager(t, "scope.watchNamespaces", "--set", "scope.type=namespace", "--set", "metrics.secure=false",
			"--set", "scope.watchNamespaces="+watch)
	}
}
