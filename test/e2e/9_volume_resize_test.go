// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package e2e

// Volume Resize – Cluster-Scoped E2E Test
//
// This test exercises the operator's volume-resizing feature against the
// cluster-scoped operator deployed by `make deploy` in TestMain.
//
// Two MarklogicCluster instances are created in TWO DIFFERENT NAMESPACES at
// the same time (one in ml-resize-a, one in ml-resize-b) and resized in
// parallel. This validates that the cluster-scoped operator can reconcile
// resize operations concurrently across namespaces.
//
// Result summary:
// At the end of the test a banner is printed for each namespace with
// PASS/FAIL plus the initial / requested / observed PVC capacity, so the
// outcome is easy to read at a glance in CI logs.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/test/utils"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
	frameworkutils "sigs.k8s.io/e2e-framework/pkg/utils"
)

// resizeNamespaces are the two parallel test namespaces. They must NOT collide
// with any other test namespace in this package.
var resizeNamespaces = []string{"ml-resize-a", "ml-resize-b"}

const (
	resizeClusterName  = "ml-resize-cluster"
	resizeGroupName    = "node"
	resizeExtraPVCName = "logs"
	resizeInitialSize  = "2Gi"
	resizeTargetSize   = "3Gi"
	resizeWaitTimeout  = 15 * time.Minute
)

// TestVolumeResizeClusterScoped resizes PVCs in two namespaces concurrently
// against the cluster-scoped operator and prints a clear pass/fail summary.
func TestVolumeResizeClusterScoped(t *testing.T) {
	trackTest(t)
	runTopLevelParallel(t)
	feature := features.New("Volume Resize — Cluster-Scoped, Multi-Namespace").
		WithLabel("type", "volume-resize")

	// ── Pre-flight: storage class must allow expansion ────────────────────────
	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		utils.CheckResizeStorageClass(ctx, t, c.Client().Resources().GetControllerRuntimeClient())
		return ctx
	})

	// ── Create both namespaces and both clusters in parallel ──────────────────
	feature.Setup(func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		// Resources mutates its namespace. Share only its concurrency-safe client.
		client := c.Client().Resources().GetControllerRuntimeClient()

		var wg sync.WaitGroup
		errCh := make(chan error, len(resizeNamespaces))
		for _, ns := range resizeNamespaces {
			ns := ns
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := createResizeNamespaceAndCluster(ctx, t, client, ns); err != nil {
					errCh <- fmt.Errorf("[%s] %w", ns, err)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		var setupErr error
		for err := range errCh {
			setupErr = errors.Join(setupErr, err)
		}
		if setupErr != nil {
			t.Fatalf("Setup failed: %v", setupErr)
		}
		return ctx
	})

	// ── Wait for node-0 in BOTH namespaces in parallel ────────────────────────
	feature.Assess("MarkLogic pods Ready in both namespaces", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client().Resources().GetControllerRuntimeClient()
		var wg sync.WaitGroup
		errCh := make(chan error, len(resizeNamespaces))
		for _, ns := range resizeNamespaces {
			ns := ns
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := utils.WaitForPodWithReader(ctx, t, client, ns, "node-0", 5*time.Minute, true); err != nil {
					errCh <- fmt.Errorf("[%s] node-0 not ready: %w", ns, err)
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("%v", err)
		}
		return ctx
	})

	// ── Trigger resize and verify outcome in parallel ─────────────────────────
	feature.Assess("PVCs resized to target size in both namespaces", func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client().Resources().GetControllerRuntimeClient()

		var (
			wg       sync.WaitGroup
			mu       sync.Mutex
			outcomes = make([]utils.ResizeOutcome, 0, len(resizeNamespaces))
		)
		for _, ns := range resizeNamespaces {
			ns := ns
			wg.Add(1)
			go func() {
				defer wg.Done()
				out := utils.ResizeAndWait(ctx, t, client, utils.ResizeRequest{
					Cluster:     ctrlclient.ObjectKey{Namespace: ns, Name: resizeClusterName},
					Group:       resizeGroupName,
					ExtraPVC:    resizeExtraPVCName,
					InitialSize: resizeInitialSize,
					TargetSize:  resizeTargetSize,
					Timeout:     resizeWaitTimeout,
				})
				mu.Lock()
				outcomes = append(outcomes, out)
				mu.Unlock()
			}()
		}
		wg.Wait()

		printResizeSummary(t, "Volume Resize — Cluster-Scoped", outcomes)

		for _, o := range outcomes {
			if !o.Passed {
				dumpResizeDiagnostics(t, o.Namespace)
				t.Errorf("[%s] resize did NOT complete: %s", o.Namespace, o.FailReason)
			}
		}
		return ctx
	})

	// ── Teardown: delete both namespaces (drops cluster + PVCs) ───────────────
	localFixtureTeardown(feature, func(ctx context.Context, t *testing.T, c *envconf.Config) context.Context {
		client := c.Client()
		for _, ns := range resizeNamespaces {
			nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
			if err := client.Resources().Delete(ctx, nsObj); err != nil && !apierrors.IsNotFound(err) {
				t.Logf("Warning: failed to delete namespace %s: %v", ns, err)
			}
		}
		return ctx
	})

	testEnv.Test(t, feature.Feature())
}

// ── Helpers ───────────────────────────────────────────────────────────────────

// createResizeNamespaceAndCluster creates the namespace and a MarklogicCluster
// with persistence size = resizeInitialSize.
func createResizeNamespaceAndCluster(ctx context.Context, t *testing.T, client ctrlclient.Client, ns string) error {
	t.Logf("[%s] creating namespace + MarklogicCluster (size=%s)", ns, resizeInitialSize)

	nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: namespaceLabels()}}
	if isEKS() {
		if err := utils.CreateTestFixture(ctx, t, client, nsObj); err != nil {
			return err
		}
	} else if err := client.Create(ctx, nsObj); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create namespace: %w", err)
	}

	r := int32(1)
	cluster := &marklogicv1.MarklogicCluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "marklogic.progress.com/v1",
			Kind:       "MarklogicCluster",
		},
		ObjectMeta: metav1.ObjectMeta{Name: resizeClusterName, Namespace: ns},
		Spec: marklogicv1.MarklogicClusterSpec{
			Image: marklogicImage,
			Auth: &marklogicv1.AdminAuth{
				AdminUsername: &adminUsername,
				AdminPassword: &adminPassword,
			},
			Persistence: &marklogicv1.Persistence{
				Enabled: true,
				Size:    resizeInitialSize,
			},
			AdditionalVolumeMounts: &[]corev1.VolumeMount{
				{
					Name:      resizeExtraPVCName,
					MountPath: "/var/opt/MarkLogic/resize-logs",
				},
			},
			AdditionalVolumeClaimTemplates: &[]corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{Name: resizeExtraPVCName},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse(resizeInitialSize),
							},
						},
					},
				},
			},
			MarkLogicGroups: []*marklogicv1.MarklogicGroups{
				{
					Name:        resizeGroupName,
					Replicas:    &r,
					IsBootstrap: true,
				},
			},
		},
	}
	if err := client.Create(ctx, cluster); err != nil {
		return fmt.Errorf("create MarklogicCluster: %w", err)
	}
	return nil
}

// dumpResizeDiagnostics prints, for a failing namespace, the resources most
// likely to explain why the resize did not complete: PVCs, the StatefulSet,
// the MarklogicCluster + MarklogicGroup CRs, recent Kubernetes events in the
// namespace, and the last 200 operator log lines that mention the namespace.
func dumpResizeDiagnostics(t *testing.T, ns string) {
	t.Helper()
	line := strings.Repeat("-", 78)
	t.Logf("\n%s\n  DIAGNOSTICS for namespace %s\n%s", line, ns, line)
	for _, cmd := range []string{
		fmt.Sprintf("kubectl get pvc -n %s -o wide", ns),
		fmt.Sprintf("kubectl describe pvc -n %s", ns),
		fmt.Sprintf("kubectl get statefulset -n %s -o wide", ns),
		fmt.Sprintf("kubectl get pods -n %s -o wide", ns),
		fmt.Sprintf("kubectl get marklogiccluster,marklogicgroup -n %s -o yaml", ns),
		fmt.Sprintf("kubectl get events -n %s --sort-by=.lastTimestamp", ns),
	} {
		p := frameworkutils.RunCommand(cmd)
		t.Logf("$ %s\n%s", cmd, p.Result())
	}
	p := frameworkutils.RunCommand(
		fmt.Sprintf("kubectl logs -n %s -l control-plane=controller-manager --tail=-1 --prefix=true", namespace),
	)
	lines := operatorLogLinesForNamespace(p.Result(), ns, 200)
	t.Logf("Operator logs mentioning %s (last %d lines):\n%s", ns, len(lines), strings.Join(lines, "\n"))
	t.Logf("%s\n", line)
}

// operatorLogLinesForNamespace returns the last limit lines of logs that mention ns.
func operatorLogLinesForNamespace(logs, ns string, limit int) []string {
	var matched []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, ns) {
			matched = append(matched, line)
		}
	}
	if len(matched) > limit {
		matched = matched[len(matched)-limit:]
	}
	return matched
}

// printResizeSummary prints an easy-to-read banner describing each namespace's
// outcome. Designed to stand out in CI log scrollback.
func printResizeSummary(t *testing.T, title string, outcomes []utils.ResizeOutcome) {
	t.Helper()
	line := strings.Repeat("=", 78)
	t.Logf("\n%s\n  %s — RESULT SUMMARY\n%s", line, title, line)
	for _, o := range outcomes {
		status := "✅ PASS"
		if !o.Passed {
			status = "❌ FAIL"
		}
		t.Logf("  [%-12s] %s  initial=%-6s  requested=%-6s  observed=%-6s  phase=%s",
			o.Namespace, status, o.InitialSize, o.RequestSize, o.ObservedSize, o.Phase)
		if !o.Passed && o.FailReason != "" {
			t.Logf("                    reason: %s", o.FailReason)
		}
	}
	t.Logf("%s\n", line)
}
