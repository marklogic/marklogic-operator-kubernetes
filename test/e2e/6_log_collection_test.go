// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package e2e

import (
	"context"
	"slices"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/marklogic/marklogic-operator-kubernetes/test/utils"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

const (
	logCollectionDisabledNamespace  = "log-test-disabled"
	logCollectionPartialNamespace   = "log-test-partial"
	logCollectionSecretEnvNamespace = "log-test-secret-env"
	logCollectionResourcesNamespace = "log-test-resources"
	logCollectionFiltersNamespace   = "log-test-filters"
	logGroupName                    = "lognode"

	logConfigMapName  = logGroupName + "-fluent-bit"
	logCollectorImage = "fluent/fluent-bit:5.2.1"
)

// TestLogCollectionDisabled tests that fluent-bit is NOT created when LogCollection.Enabled is false
func TestLogCollectionDisabled(t *testing.T) {
	trackTest(t)
	runTopLevelParallel(t)
	feature := features.New("Log Collection Disabled Test").WithLabel("type", "log-collection-disabled")

	replicas := int32(1)
	adminUser := "admin"
	adminPass := "Admin@8001"
	testNamespace := logCollectionDisabledNamespace

	mlclusterDisabled := &marklogicv1.MarklogicCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "marklogic.progress.com/v1",
			Kind:       "MarklogicCluster",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ml-no-logs",
			Namespace: testNamespace,
		},
		Spec: marklogicv1.MarklogicClusterSpec{
			Image: marklogicImage,
			Auth: &marklogicv1.AdminAuth{
				AdminUsername: &adminUser,
				AdminPassword: &adminPass,
			},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{
				{
					Name:        logGroupName,
					Replicas:    &replicas,
					IsBootstrap: true,
				},
			},
			LogCollection: &marklogicv1.LogCollection{
				Enabled: false, // Explicitly disabled
			},
		},
	}

	// Setup namespace and cluster
	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()

		if err := ensureFreshNamespace(ctx, c, testNamespace); err != nil {
			t.Fatalf("Failed to reset namespace %s: %v", testNamespace, err)
		}

		namespace := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   testNamespace,
				Labels: namespaceLabels(),
			},
		}
		if err := client.Resources().Create(ctx, namespace); err != nil {
			t.Fatalf("Failed to create namespace: %s", err)
		}

		if err := client.Resources(testNamespace).Create(ctx, mlclusterDisabled); err != nil {
			t.Fatalf("Failed to create MarklogicCluster: %s", err)
		}

		if err := wait.For(
			conditions.New(client.Resources()).ResourceMatch(mlclusterDisabled, func(object k8s.Object) bool {
				return true
			}),
			wait.WithTimeout(3*time.Minute),
			wait.WithInterval(5*time.Second),
		); err != nil {
			t.Fatal(err)
		}
		return ctx
	})

	// Verify pod created
	feature.Assess("Pod created without fluent-bit", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		podName := "lognode-0"
		err := utils.WaitForPod(ctx, t, client, testNamespace, podName, 120*time.Second)
		if err != nil {
			t.Fatalf("Failed to wait for pod creation: %v", err)
		}

		var pod corev1.Pod
		if err := client.Resources().Get(ctx, podName, testNamespace, &pod); err != nil {
			t.Fatalf("Failed to get pod: %v", err)
		}

		// Verify only 1 container exists (marklogic-server only)
		if len(pod.Spec.Containers) != 1 {
			t.Fatalf("Expected 1 container when log collection disabled, found %d", len(pod.Spec.Containers))
		}

		if pod.Spec.Containers[0].Name != "marklogic-server" {
			t.Fatalf("Expected only marklogic-server container, got %s", pod.Spec.Containers[0].Name)
		}

		t.Log("Verified fluent-bit container is NOT created when LogCollection is disabled")
		return ctx
	})

	// Verify ConfigMap is NOT created
	feature.Assess("Fluent-bit ConfigMap not created", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		var cm corev1.ConfigMap
		if err := c.Client().Resources().Get(ctx, logConfigMapName, testNamespace, &cm); !apierrors.IsNotFound(err) {
			t.Fatalf("Expected NotFound for disabled ConfigMap %s, got %v", logConfigMapName, err)
		}
		t.Log("Verified fluent-bit ConfigMap is NOT created when LogCollection is disabled")
		return ctx
	})

	// Cleanup
	feature.Teardown(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		if err := client.Resources(testNamespace).Delete(ctx, mlclusterDisabled); err != nil {
			t.Fatalf("Failed to delete MarklogicCluster: %s", err)
		}
		if err := client.Resources().Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}); err != nil {
			t.Fatalf("Failed to delete namespace: %s", err)
		}
		return ctx
	})

	testEnv.Test(t, feature.Feature())
}

// TestLogCollectionPartialLogs tests selective log file collection
func TestLogCollectionPartialLogs(t *testing.T) {
	trackTest(t)
	runTopLevelParallel(t)
	feature := features.New("Log Collection Partial Logs Test").WithLabel("type", "log-collection-partial")

	replicas := int32(1)
	adminUser := "admin"
	adminPass := "Admin@8001"
	testNamespace := logCollectionPartialNamespace

	mlclusterPartial := &marklogicv1.MarklogicCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "marklogic.progress.com/v1",
			Kind:       "MarklogicCluster",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ml-partial-logs",
			Namespace: testNamespace,
		},
		Spec: marklogicv1.MarklogicClusterSpec{
			Image: marklogicImage,
			Auth: &marklogicv1.AdminAuth{
				AdminUsername: &adminUser,
				AdminPassword: &adminPass,
			},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{
				{
					Name:        logGroupName,
					Replicas:    &replicas,
					IsBootstrap: true,
				},
			},
			LogCollection: &marklogicv1.LogCollection{
				Enabled: true,
				Image:   logCollectorImage,
				Files: marklogicv1.LogFilesConfig{
					ErrorLogs:   true,  // Only error logs
					AccessLogs:  false, // Disabled
					RequestLogs: false, // Disabled
					CrashLogs:   false, // Disabled
					AuditLogs:   false, // Disabled
				},
			},
		},
	}

	// Setup namespace and cluster
	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()

		if err := ensureFreshNamespace(ctx, c, testNamespace); err != nil {
			t.Fatalf("Failed to reset namespace %s: %v", testNamespace, err)
		}

		namespace := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   testNamespace,
				Labels: namespaceLabels(),
			},
		}
		if err := client.Resources().Create(ctx, namespace); err != nil {
			t.Fatalf("Failed to create namespace: %s", err)
		}

		if err := client.Resources(testNamespace).Create(ctx, mlclusterPartial); err != nil {
			t.Fatalf("Failed to create MarklogicCluster: %s", err)
		}

		if err := wait.For(
			conditions.New(client.Resources()).ResourceMatch(mlclusterPartial, func(object k8s.Object) bool {
				return true
			}),
			wait.WithTimeout(3*time.Minute),
			wait.WithInterval(5*time.Second),
		); err != nil {
			t.Fatal(err)
		}
		return ctx
	})

	// Verify pod created with fluent-bit
	feature.Assess("Pod created with fluent-bit for partial logs", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		utils.WaitForFluentBit(ctx, t, c, testNamespace, logGroupName, logCollectorImage)
		t.Log("Verified pod created with fluent-bit container for partial log collection")
		return ctx
	})

	// Verify ConfigMap contains only error logs
	feature.Assess("Fluent-bit ConfigMap has only error logs", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		inputs := utils.ReadLogPipeline(ctx, t, c, testNamespace, logConfigMapName, "*").Inputs
		if len(inputs) != 1 || inputs[0].Name != "tail" || inputs[0].Path != "/var/opt/MarkLogic/Logs/*ErrorLog.txt" {
			t.Fatal("Expected only the ErrorLog tail input")
		}
		t.Log("Verified only error logs are configured in fluent-bit")
		return ctx
	})

	// Cleanup
	feature.Teardown(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		if err := client.Resources(testNamespace).Delete(ctx, mlclusterPartial); err != nil {
			t.Fatalf("Failed to delete MarklogicCluster: %s", err)
		}
		if err := client.Resources().Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}); err != nil {
			t.Fatalf("Failed to delete namespace: %s", err)
		}
		return ctx
	})

	testEnv.Test(t, feature.Feature())
}

func TestLogCollectionSecretBackedEnvironment(t *testing.T) {
	trackTest(t)
	runTopLevelParallel(t)
	feature := features.New("Log Collection Secret-Backed Environment Test").WithLabel("type", "log-collection-secret-env")

	replicas := int32(1)
	adminUser := "admin"
	adminPass := "Admin@8001"
	testNamespace := logCollectionSecretEnvNamespace

	mlclusterSecretEnv := &marklogicv1.MarklogicCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "marklogic.progress.com/v1",
			Kind:       "MarklogicCluster",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ml-secret-env",
			Namespace: testNamespace,
		},
		Spec: marklogicv1.MarklogicClusterSpec{
			Image: marklogicImage,
			Auth: &marklogicv1.AdminAuth{
				AdminUsername: &adminUser,
				AdminPassword: &adminPass,
			},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{
				{
					Name:        logGroupName,
					Replicas:    &replicas,
					IsBootstrap: true,
				},
			},
			LogCollection: &marklogicv1.LogCollection{
				Enabled: true,
				Image:   logCollectorImage,
				Env: []corev1.EnvVar{
					{
						Name: "OTEL_AUTH_TOKEN",
						ValueFrom: &corev1.EnvVarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{Name: "otel-auth"},
								Key:                  "token",
							},
						},
					},
				},
				Files: marklogicv1.LogFilesConfig{ErrorLogs: true},
			},
		},
	}

	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()

		if err := ensureFreshNamespace(ctx, c, testNamespace); err != nil {
			t.Fatalf("Failed to reset namespace %s: %v", testNamespace, err)
		}

		namespace := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   testNamespace,
				Labels: namespaceLabels(),
			},
		}
		if err := client.Resources().Create(ctx, namespace); err != nil {
			t.Fatalf("Failed to create namespace: %s", err)
		}

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "otel-auth", Namespace: testNamespace},
			StringData: map[string]string{"token": "test-token"},
		}
		if err := client.Resources(testNamespace).Create(ctx, secret); err != nil {
			t.Fatalf("Failed to create OpenTelemetry authentication secret: %s", err)
		}

		if err := client.Resources(testNamespace).Create(ctx, mlclusterSecretEnv); err != nil {
			t.Fatalf("Failed to create MarklogicCluster: %s", err)
		}

		// Create() already persists the resource in the API server; pod startup is validated in the assessment phase.
		return ctx
	})

	feature.Assess("Fluent-bit references the OpenTelemetry authentication secret", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		fluentBitContainer := utils.WaitForFluentBit(ctx, t, c, testNamespace, logGroupName, logCollectorImage)
		utils.ReadLogPipeline(ctx, t, c, testNamespace, logConfigMapName, "*")
		for _, envVar := range fluentBitContainer.Env {
			if envVar.Name != "OTEL_AUTH_TOKEN" {
				continue
			}
			if envVar.Value != "" || envVar.ValueFrom == nil || envVar.ValueFrom.SecretKeyRef == nil {
				t.Fatal("OTEL_AUTH_TOKEN is not sourced from a Secret")
			}
			if envVar.ValueFrom.SecretKeyRef.Name != "otel-auth" || envVar.ValueFrom.SecretKeyRef.Key != "token" {
				t.Fatal("Expected OTEL_AUTH_TOKEN to reference otel-auth/token")
			}
			t.Log("Verified Fluent-bit references the OpenTelemetry authentication secret")
			return ctx
		}

		t.Fatal("OTEL_AUTH_TOKEN environment variable not found on Fluent-bit")
		return ctx
	})

	feature.Teardown(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		if err := client.Resources(testNamespace).Delete(ctx, mlclusterSecretEnv); err != nil {
			t.Fatalf("Failed to delete MarklogicCluster: %s", err)
		}
		if err := client.Resources().Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}); err != nil {
			t.Fatalf("Failed to delete namespace: %s", err)
		}
		return ctx
	})

	testEnv.Test(t, feature.Feature())
}

// TestLogCollectionCustomResources tests custom resource configuration for fluent-bit
func TestLogCollectionCustomResources(t *testing.T) {
	trackTest(t)
	runTopLevelParallel(t)
	feature := features.New("Log Collection Custom Resources Test").WithLabel("type", "log-collection-resources")

	replicas := int32(1)
	adminUser := "admin"
	adminPass := "Admin@8001"
	testNamespace := logCollectionResourcesNamespace

	customResources := &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("50m"),
			corev1.ResourceMemory: resource.MustParse("100Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("150m"),
			corev1.ResourceMemory: resource.MustParse("300Mi"),
		},
	}

	mlclusterCustom := &marklogicv1.MarklogicCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "marklogic.progress.com/v1",
			Kind:       "MarklogicCluster",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ml-custom-resources",
			Namespace: testNamespace,
		},
		Spec: marklogicv1.MarklogicClusterSpec{
			Image: marklogicImage,
			Auth: &marklogicv1.AdminAuth{
				AdminUsername: &adminUser,
				AdminPassword: &adminPass,
			},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{
				{
					Name:        logGroupName,
					Replicas:    &replicas,
					IsBootstrap: true,
				},
			},
			LogCollection: &marklogicv1.LogCollection{
				Enabled:   true,
				Image:     logCollectorImage,
				Resources: customResources,
				Files: marklogicv1.LogFilesConfig{
					ErrorLogs: true,
				},
			},
		},
	}

	// Setup namespace and cluster
	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()

		if err := ensureFreshNamespace(ctx, c, testNamespace); err != nil {
			t.Fatalf("Failed to reset namespace %s: %v", testNamespace, err)
		}

		namespace := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   testNamespace,
				Labels: namespaceLabels(),
			},
		}
		if err := client.Resources().Create(ctx, namespace); err != nil {
			t.Fatalf("Failed to create namespace: %s", err)
		}

		if err := client.Resources(testNamespace).Create(ctx, mlclusterCustom); err != nil {
			t.Fatalf("Failed to create MarklogicCluster: %s", err)
		}

		if err := wait.For(
			conditions.New(client.Resources()).ResourceMatch(mlclusterCustom, func(object k8s.Object) bool {
				return true
			}),
			wait.WithTimeout(3*time.Minute),
			wait.WithInterval(5*time.Second),
		); err != nil {
			t.Fatal(err)
		}
		return ctx
	})

	// Verify pod created
	feature.Assess("Pod created with custom resources", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		utils.WaitForFluentBit(ctx, t, c, testNamespace, logGroupName, logCollectorImage)
		utils.ReadLogPipeline(ctx, t, c, testNamespace, logConfigMapName, "*")
		return ctx
	})

	// Verify custom resources are applied
	feature.Assess("Custom resources applied to fluent-bit", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		podName := "lognode-0"

		var pod corev1.Pod
		if err := client.Resources().Get(ctx, podName, testNamespace, &pod); err != nil {
			t.Fatalf("Failed to get pod: %v", err)
		}

		// Find fluent-bit container
		var fluentBitContainer *corev1.Container
		for i, container := range pod.Spec.Containers {
			if container.Name == "fluent-bit" {
				fluentBitContainer = &pod.Spec.Containers[i]
				break
			}
		}

		if fluentBitContainer == nil {
			t.Fatal("Fluent-bit container not found")
		}

		// Verify custom CPU request
		cpuRequest := fluentBitContainer.Resources.Requests[corev1.ResourceCPU]
		expectedCPU := resource.MustParse("50m")
		if cpuRequest.Cmp(expectedCPU) != 0 {
			t.Fatalf("Expected custom CPU request %v, got %v", expectedCPU, cpuRequest)
		}

		// Verify custom memory request
		memRequest := fluentBitContainer.Resources.Requests[corev1.ResourceMemory]
		expectedMem := resource.MustParse("100Mi")
		if memRequest.Cmp(expectedMem) != 0 {
			t.Fatalf("Expected custom memory request %v, got %v", expectedMem, memRequest)
		}

		// Verify custom CPU limit
		cpuLimit := fluentBitContainer.Resources.Limits[corev1.ResourceCPU]
		expectedCPULimit := resource.MustParse("150m")
		if cpuLimit.Cmp(expectedCPULimit) != 0 {
			t.Fatalf("Expected custom CPU limit %v, got %v", expectedCPULimit, cpuLimit)
		}

		// Verify custom memory limit
		memLimit := fluentBitContainer.Resources.Limits[corev1.ResourceMemory]
		expectedMemLimit := resource.MustParse("300Mi")
		if memLimit.Cmp(expectedMemLimit) != 0 {
			t.Fatalf("Expected custom memory limit %v, got %v", expectedMemLimit, memLimit)
		}

		t.Log("Verified custom resources are correctly applied to fluent-bit container")
		return ctx
	})

	// Cleanup
	feature.Teardown(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		if err := client.Resources(testNamespace).Delete(ctx, mlclusterCustom); err != nil {
			t.Fatalf("Failed to delete MarklogicCluster: %s", err)
		}
		if err := client.Resources().Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}); err != nil {
			t.Fatalf("Failed to delete namespace: %s", err)
		}
		return ctx
	})

	testEnv.Test(t, feature.Feature())
}

// TestLogCollectionCustomFilters tests custom filters configuration
func TestLogCollectionCustomFilters(t *testing.T) {
	trackTest(t)
	runTopLevelParallel(t)
	feature := features.New("Log Collection Custom Filters Test").WithLabel("type", "log-collection-filters")

	replicas := int32(1)
	adminUser := "admin"
	adminPass := "Admin@8001"
	testNamespace := logCollectionFiltersNamespace

	customFilters := `- name: grep
  match: "*"
  regex: log ERROR
- name: modify
  match: "*"
  add:
    - custom_field custom_value`

	mlclusterFilters := &marklogicv1.MarklogicCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "marklogic.progress.com/v1",
			Kind:       "MarklogicCluster",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ml-custom-filters",
			Namespace: testNamespace,
		},
		Spec: marklogicv1.MarklogicClusterSpec{
			Image: marklogicImage,
			Auth: &marklogicv1.AdminAuth{
				AdminUsername: &adminUser,
				AdminPassword: &adminPass,
			},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{
				{
					Name:        logGroupName,
					Replicas:    &replicas,
					IsBootstrap: true,
				},
			},
			LogCollection: &marklogicv1.LogCollection{
				Enabled: true,
				Image:   logCollectorImage,
				Files: marklogicv1.LogFilesConfig{
					ErrorLogs: true,
				},
				Filters: customFilters,
				Outputs: "- name: stdout\n  match: kube.marklogic.logs.error\n  format: json_lines",
			},
		},
	}

	// Setup namespace and cluster
	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()

		if err := ensureFreshNamespace(ctx, c, testNamespace); err != nil {
			t.Fatalf("Failed to reset namespace %s: %v", testNamespace, err)
		}

		namespace := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   testNamespace,
				Labels: namespaceLabels(),
			},
		}
		if err := client.Resources().Create(ctx, namespace); err != nil {
			t.Fatalf("Failed to create namespace: %s", err)
		}

		if err := client.Resources(testNamespace).Create(ctx, mlclusterFilters); err != nil {
			t.Fatalf("Failed to create MarklogicCluster: %s", err)
		}

		if err := wait.For(
			conditions.New(client.Resources()).ResourceMatch(mlclusterFilters, func(object k8s.Object) bool {
				return true
			}),
			wait.WithTimeout(3*time.Minute),
			wait.WithInterval(5*time.Second),
		); err != nil {
			t.Fatal(err)
		}
		return ctx
	})

	// Verify pod created
	feature.Assess("Pod created with custom filters", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		utils.WaitForFluentBit(ctx, t, c, testNamespace, logGroupName, logCollectorImage)
		return ctx
	})

	// Verify custom filters are in ConfigMap
	feature.Assess("Custom filters in fluent-bit ConfigMap", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		filters := utils.ReadLogPipeline(ctx, t, c, testNamespace, logConfigMapName, "kube.marklogic.logs.error").Filters
		if len(filters) != 2 || filters[0].Name != "grep" || filters[0].Match != "*" || filters[0].Regex != "log ERROR" ||
			filters[1].Name != "modify" || filters[1].Match != "*" || !slices.Equal(filters[1].Add, []string{"custom_field custom_value"}) {
			t.Fatal("Expected the configured grep and modify filters in order")
		}
		t.Log("Verified custom filters are correctly configured in fluent-bit")
		return ctx
	})

	// Cleanup
	feature.Teardown(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		if err := client.Resources(testNamespace).Delete(ctx, mlclusterFilters); err != nil {
			t.Fatalf("Failed to delete MarklogicCluster: %s", err)
		}
		if err := client.Resources().Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}); err != nil {
			t.Fatalf("Failed to delete namespace: %s", err)
		}
		return ctx
	})

	testEnv.Test(t, feature.Feature())
}
