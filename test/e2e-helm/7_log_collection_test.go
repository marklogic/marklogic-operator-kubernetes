// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package e2ehelm

import (
	"context"
	"slices"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/test/utils"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

const (
	logNS        = "ml-ns-log" // must be in watchedNamespaces
	logGroupName = "lognode"

	logConfigMapName  = logGroupName + "-fluent-bit"
	logCollectorImage = "fluent/fluent-bit:5.2.1"
)

func createLogCluster(ctx context.Context, t *testing.T, c *envconf.Config, cr *marklogicv1.MarklogicCluster) {
	t.Helper()
	cleanupWatchedWorkload(ctx, t, c, logNS)
	createLogClusterAfterCleanup(ctx, t, c, cr)
}

func createLogClusterAfterCleanup(ctx context.Context, t *testing.T, c *envconf.Config, cr *marklogicv1.MarklogicCluster) {
	t.Helper()
	client := c.Client()
	if err := client.Resources(logNS).Create(ctx, cr); err != nil {
		t.Fatalf("Failed to create MarklogicCluster %s/%s: %v", logNS, cr.Name, err)
	}

	if err := wait.For(
		conditions.New(client.Resources()).ResourceMatch(cr, func(object k8s.Object) bool { return true }),
		wait.WithTimeout(3*time.Minute),
		wait.WithInterval(5*time.Second),
	); err != nil {
		logDiagnostics(t, logNS)
		t.Fatal(err)
	}
}

// TestLogCollectionDisabled verifies that fluent-bit is NOT created when
// LogCollection.Enabled is false.
func TestLogCollectionDisabled(t *testing.T) {
	trackTest(t)
	feature := features.New("Log Collection Disabled").WithLabel("type", "log-collection-disabled")
	var before utils.DisabledLogCollection

	cr := &marklogicv1.MarklogicCluster{
		TypeMeta:   metav1.TypeMeta{APIVersion: "marklogic.progress.com/v1", Kind: "MarklogicCluster"},
		ObjectMeta: metav1.ObjectMeta{Name: "ml-no-logs", Namespace: logNS},
		Spec: marklogicv1.MarklogicClusterSpec{
			Image: marklogicImage,
			Auth:  &marklogicv1.AdminAuth{AdminUsername: &adminUsername, AdminPassword: &adminPassword},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{
				{Name: logGroupName, Replicas: &replicas, IsBootstrap: true},
			},
			LogCollection: &marklogicv1.LogCollection{Enabled: false},
		},
	}

	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		cleanupWatchedWorkload(ctx, t, c, logNS)
		var err error
		before, err = utils.CaptureDisabledLogCollection(ctx, c.Client().Resources().GetControllerRuntimeClient(), logNS, logConfigMapName)
		if err != nil {
			t.Fatal(err)
		}
		createLogClusterAfterCleanup(ctx, t, c, cr)
		return ctx
	})

	feature.Assess("Pod created without fluent-bit container", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		if err := utils.WaitForPod(ctx, t, client, logNS, "lognode-0", 300*time.Second); err != nil {
			logDiagnostics(t, logNS)
			t.Fatalf("Failed to wait for pod: %v", err)
		}
		var pod corev1.Pod
		if err := client.Resources().Get(ctx, "lognode-0", logNS, &pod); err != nil {
			t.Fatalf("Failed to get pod: %v", err)
		}
		if err := before.CheckPod(&pod); err != nil {
			t.Fatal(err)
		}
		return ctx
	})

	feature.Assess("Fluent-bit ConfigMap not created", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		if err := before.CheckConfigMaps(ctx, c.Client().Resources().GetControllerRuntimeClient()); err != nil {
			t.Fatal(err)
		}
		t.Log("Verified the group ConfigMap is absent and the legacy fluent-bit ConfigMap is unchanged or still absent")
		return ctx
	})

	feature.Teardown(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		cleanupWatchedWorkload(ctx, t, c, logNS)
		return ctx
	})

	testEnv.Test(t, feature.Feature())
}

// TestLogCollectionPartialLogs verifies that only the requested log files are configured
// in the fluent-bit ConfigMap.
func TestLogCollectionPartialLogs(t *testing.T) {
	trackTest(t)
	feature := features.New("Log Collection Partial Logs").WithLabel("type", "log-collection-partial")

	cr := &marklogicv1.MarklogicCluster{
		TypeMeta:   metav1.TypeMeta{APIVersion: "marklogic.progress.com/v1", Kind: "MarklogicCluster"},
		ObjectMeta: metav1.ObjectMeta{Name: "ml-partial-logs", Namespace: logNS},
		Spec: marklogicv1.MarklogicClusterSpec{
			Image: marklogicImage,
			Auth:  &marklogicv1.AdminAuth{AdminUsername: &adminUsername, AdminPassword: &adminPassword},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{
				{Name: logGroupName, Replicas: &replicas, IsBootstrap: true},
			},
			LogCollection: &marklogicv1.LogCollection{
				Enabled: true,
				Image:   logCollectorImage,
				Files: marklogicv1.LogFilesConfig{
					ErrorLogs:   true,
					AccessLogs:  false,
					RequestLogs: false,
					CrashLogs:   false,
					AuditLogs:   false,
				},
			},
		},
	}

	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		createLogCluster(ctx, t, c, cr)
		return ctx
	})

	feature.Assess("Pod created with fluent-bit container", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		utils.WaitForFluentBit(ctx, t, c, logNS, logGroupName, logCollectorImage)
		t.Log("Verified: pod has fluent-bit container for partial log collection")
		return ctx
	})

	feature.Assess("Fluent-bit ConfigMap has only error logs", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		inputs := utils.ReadLogPipeline(ctx, t, c, logNS, logConfigMapName, "*").Inputs
		if len(inputs) != 1 || inputs[0].Name != "tail" || inputs[0].Path != "/var/opt/MarkLogic/Logs/*ErrorLog.txt" {
			t.Fatal("Expected only the ErrorLog tail input")
		}
		t.Log("Verified: only error logs are configured in fluent-bit")
		return ctx
	})

	feature.Teardown(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		cleanupWatchedWorkload(ctx, t, c, logNS)
		return ctx
	})

	testEnv.Test(t, feature.Feature())
}

// TestLogCollectionCustomResources verifies that custom resource requests/limits for the
// fluent-bit sidecar are applied correctly.
func TestLogCollectionCustomResources(t *testing.T) {
	trackTest(t)
	feature := features.New("Log Collection Custom Resources").WithLabel("type", "log-collection-resources")

	customRes := &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("100Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("150m"),
			corev1.ResourceMemory: resource.MustParse("300Mi"),
		},
	}

	cr := &marklogicv1.MarklogicCluster{
		TypeMeta:   metav1.TypeMeta{APIVersion: "marklogic.progress.com/v1", Kind: "MarklogicCluster"},
		ObjectMeta: metav1.ObjectMeta{Name: "ml-custom-resources", Namespace: logNS},
		Spec: marklogicv1.MarklogicClusterSpec{
			Image: marklogicImage,
			Auth:  &marklogicv1.AdminAuth{AdminUsername: &adminUsername, AdminPassword: &adminPassword},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{
				{Name: logGroupName, Replicas: &replicas, IsBootstrap: true},
			},
			LogCollection: &marklogicv1.LogCollection{
				Enabled:   true,
				Image:     logCollectorImage,
				Resources: customRes,
				Files:     marklogicv1.LogFilesConfig{ErrorLogs: true},
			},
		},
	}

	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		createLogCluster(ctx, t, c, cr)
		return ctx
	})

	feature.Assess("Pod created with custom resources", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		utils.WaitForFluentBit(ctx, t, c, logNS, logGroupName, logCollectorImage)
		utils.ReadLogPipeline(ctx, t, c, logNS, logConfigMapName, "*")
		return ctx
	})

	feature.Assess("Custom resources are applied to fluent-bit container", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		var pod corev1.Pod
		if err := c.Client().Resources().Get(ctx, "lognode-0", logNS, &pod); err != nil {
			t.Fatalf("Failed to get pod: %v", err)
		}
		var fb *corev1.Container
		for i := range pod.Spec.Containers {
			if pod.Spec.Containers[i].Name == "fluent-bit" {
				fb = &pod.Spec.Containers[i]
				break
			}
		}
		if fb == nil {
			t.Fatal("fluent-bit container not found in pod")
		}
		checkResource := func(name string, got, want resource.Quantity) {
			if got.Cmp(want) != 0 {
				t.Fatalf("fluent-bit %s: expected %v, got %v", name, want, got)
			}
		}
		checkResource("CPU request", fb.Resources.Requests[corev1.ResourceCPU], resource.MustParse("50m"))
		checkResource("Memory request", fb.Resources.Requests[corev1.ResourceMemory], resource.MustParse("100Mi"))
		checkResource("CPU limit", fb.Resources.Limits[corev1.ResourceCPU], resource.MustParse("150m"))
		checkResource("Memory limit", fb.Resources.Limits[corev1.ResourceMemory], resource.MustParse("300Mi"))
		t.Log("Verified: custom resources are correctly applied to fluent-bit container")
		return ctx
	})

	feature.Teardown(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		cleanupWatchedWorkload(ctx, t, c, logNS)
		return ctx
	})

	testEnv.Test(t, feature.Feature())
}

// TestLogCollectionCustomFilters verifies that custom fluent-bit filter configuration
// is correctly written to the fluent-bit ConfigMap.
func TestLogCollectionCustomFilters(t *testing.T) {
	trackTest(t)
	feature := features.New("Log Collection Custom Filters").WithLabel("type", "log-collection-filters")

	customFilters := `- name: grep
  match: "*"
  regex: log ERROR
- name: modify
  match: "*"
  add:
    - custom_field custom_value`

	cr := &marklogicv1.MarklogicCluster{
		TypeMeta:   metav1.TypeMeta{APIVersion: "marklogic.progress.com/v1", Kind: "MarklogicCluster"},
		ObjectMeta: metav1.ObjectMeta{Name: "ml-custom-filters", Namespace: logNS},
		Spec: marklogicv1.MarklogicClusterSpec{
			Image: marklogicImage,
			Auth:  &marklogicv1.AdminAuth{AdminUsername: &adminUsername, AdminPassword: &adminPassword},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{
				{Name: logGroupName, Replicas: &replicas, IsBootstrap: true},
			},
			LogCollection: &marklogicv1.LogCollection{
				Enabled: true,
				Image:   logCollectorImage,
				Files:   marklogicv1.LogFilesConfig{ErrorLogs: true},
				Filters: customFilters,
				Outputs: "- name: stdout\n  match: kube.marklogic.logs.error\n  format: json_lines",
			},
		},
	}

	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		createLogCluster(ctx, t, c, cr)
		return ctx
	})

	feature.Assess("Pod created with custom filters", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		utils.WaitForFluentBit(ctx, t, c, logNS, logGroupName, logCollectorImage)
		return ctx
	})

	feature.Assess("Custom filters are in fluent-bit ConfigMap", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		filters := utils.ReadLogPipeline(ctx, t, c, logNS, logConfigMapName, "kube.marklogic.logs.error").Filters
		if len(filters) != 2 || filters[0].Name != "grep" || filters[0].Match != "*" || filters[0].Regex != "log ERROR" ||
			filters[1].Name != "modify" || filters[1].Match != "*" || !slices.Equal(filters[1].Add, []string{"custom_field custom_value"}) {
			t.Fatal("Expected the configured grep and modify filters in order")
		}
		t.Log("Verified: custom filters are correctly configured in fluent-bit")
		return ctx
	})

	feature.Teardown(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		cleanupWatchedWorkload(ctx, t, c, logNS)
		return ctx
	})

	testEnv.Test(t, feature.Feature())
}
