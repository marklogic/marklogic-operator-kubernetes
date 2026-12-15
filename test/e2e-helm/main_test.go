// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

// Package e2ehelm contains end-to-end tests for the MarkLogic Operator installed via Helm
// in namespace-scoped mode (scope.type=namespace).
//
// Unlike the test/e2e package — which deploys the operator via `make deploy` (kustomize,
// cluster-scoped ClusterRole/ClusterRoleBinding) and then patches WATCH_NAMESPACE at
// runtime — this package installs the operator using the Helm chart with:
//
//	scope.type=namespace
//	scope.watchNamespaces=<watched namespaces>
//	metrics.secure=false
//
// This means the operator runs with only Role/RoleBinding per watched namespace and
// NO ClusterRole backstop, which is the only way to truly validate namespace-scoped RBAC.
package e2ehelm

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	testutils "github.com/marklogic/marklogic-operator-kubernetes/test/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/e2e-framework/klient/conf"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/env"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/envfuncs"
	e2eutils "sigs.k8s.io/e2e-framework/pkg/utils"
)

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

var helmNS = envOrDefault("E2E_OPERATOR_NAMESPACE", "marklogic-operator-system")

// helmRelease is the Helm release name used for install/uninstall.
var helmRelease = envOrDefault("E2E_OPERATOR_RELEASE", "marklogic-operator")

// helmChart is the path to the local chart (relative to repo root, where make runs).
const helmChart = "charts/marklogic-operator-kubernetes"

// watchedNamespaces is the comma-separated list of namespaces the operator watches.
// Every test namespace in this suite must appear here — the namespace-scoped operator
// only has a Role/RoleBinding in these namespaces (no ClusterRole backstop).
var watchedNamespaces = envOrDefault("E2E_WATCHED_NAMESPACES", "ml-ns-test,ml-ns-ednode,ml-ns-tls,ml-ns-tls-named,ml-ns-tls-ednode,ml-ns-haproxy-path,ml-ns-haproxy,ml-ns-log,ml-ns-resize-a,ml-ns-resize-b,ml-ns-vac,ml-ns-object-storage")

var (
	testEnv             env.Environment
	dockerImage         = os.Getenv("E2E_DOCKER_IMAGE")
	marklogicImage      = os.Getenv("E2E_MARKLOGIC_IMAGE_VERSION")
	useExistingOperator = strings.EqualFold(os.Getenv("E2E_USE_EXISTING_OPERATOR"), "true")

	// Shared credentials and container name used across all test files in this package.
	adminUsername   = "admin"
	adminPassword   = "Admin@8001"
	mlContainerName = "marklogic-server"
	replicas        = int32(1)
)

// namespaceLabels returns labels to apply to test namespaces.
// Istio ambient mode is not used in this suite, so no extra labels are needed.
func namespaceLabels() map[string]string {
	return nil
}

// ── Test summary tracker ──────────────────────────────────────────────────────

type testResult struct {
	name    string
	passed  bool
	skipped bool
}

var (
	trackMu      sync.Mutex
	trackedTests []testResult
)

// trackTest registers t in the global summary. Call it at the top of each Test* function.
// t.Cleanup runs after the test (and all its sub-tests) complete, so t.Failed()/t.Skipped() are final.
func trackTest(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		trackMu.Lock()
		trackedTests = append(trackedTests, testResult{
			name:    t.Name(),
			passed:  !t.Failed() && !t.Skipped(),
			skipped: t.Skipped(),
		})
		trackMu.Unlock()
	})
}

// printTestSummary logs a structured summary of all tracked tests to stdout.
func printTestSummary() {
	trackMu.Lock()
	results := make([]testResult, len(trackedTests))
	copy(results, trackedTests)
	trackMu.Unlock()

	total := len(results)
	passed := 0
	var failed []string
	skipped := 0
	for _, r := range results {
		if r.skipped {
			skipped++
		} else if r.passed {
			passed++
		} else {
			failed = append(failed, r.name)
		}
	}

	fmt.Println()
	fmt.Println("╔══════════════════════════════════════════════════════════════╗")
	fmt.Println("║               E2E-HELM TEST SUITE SUMMARY                   ║")
	fmt.Println("╠══════════════════════════════════════════════════════════════╣")
	fmt.Printf("║  Top-level tests: %-42d║\n", total)
	fmt.Printf("║  Passed  : %-50d║\n", passed)
	fmt.Printf("║  Skipped : %-50d║\n", skipped)
	fmt.Printf("║  Failed  : %-50d║\n", len(failed))
	if len(failed) > 0 {
		fmt.Println("╠══════════════════════════════════════════════════════════════╣")
		fmt.Println("║  Failed tests:                                               ║")
		for _, name := range failed {
			// Truncate long names to fit the box
			if len(name) > 49 {
				name = name[:46] + "..."
			}
			fmt.Printf("║    ✗ %-57s║\n", name)
		}
	}
	fmt.Println("╚══════════════════════════════════════════════════════════════╝")
	testutils.PrintSkippedChecks()
	fmt.Println()
}

// logDiagnostics dumps pods, statefulsets, services, and MarklogicCluster resources
// for the given namespace, plus the last 50 lines of the operator pod logs.
// Call this immediately before a fatal pod-readiness assertion to get actionable context.
func logDiagnostics(t *testing.T, ns string) {
	t.Helper()
	for _, cmd := range []string{
		fmt.Sprintf("kubectl get pods -n %s -o wide", ns),
		fmt.Sprintf("kubectl get statefulsets -n %s", ns),
		fmt.Sprintf("kubectl get services -n %s", ns),
		fmt.Sprintf("kubectl get marklogicclusters -n %s", ns),
	} {
		p := e2eutils.RunCommand(cmd)
		t.Logf("$ %s\n%s", cmd, p.Result())
	}
	// Operator logs give context on reconciliation failures and CrashLoopBackOff.
	p := e2eutils.RunCommand(
		fmt.Sprintf("kubectl logs -n %s -l control-plane=controller-manager --tail=50 --prefix=true", helmNS),
	)
	t.Logf("Operator logs (last 50 lines):\n%s", p.Result())
}

func cleanupWatchedWorkload(ctx context.Context, t *testing.T, cfg *envconf.Config, namespace string) {
	t.Helper()
	resources := cfg.Client().Resources(namespace)
	if err := marklogicv1.AddToScheme(resources.GetScheme()); err != nil {
		t.Fatal(err)
	}
	if err := testutils.CleanupWatchedWorkload(ctx, resources.GetControllerRuntimeClient(), namespace); err != nil {
		t.Fatal(err)
	}
}

func TestMain(m *testing.M) {
	path := conf.ResolveKubeConfigFile()
	cfg, err := envconf.NewFromFlags()
	if err != nil {
		log.Fatalf("Failed to create config: %s", err)
	}
	cfg = cfg.WithKubeconfigFile(path)
	testEnv = env.NewWithConfig(cfg)

	log.Printf("e2e-helm: docker image: %s", dockerImage)
	log.Printf("e2e-helm: marklogic image: %s", marklogicImage)
	log.Printf("e2e-helm: watched namespaces: %s", watchedNamespaces)
	log.Printf("e2e-helm: operator namespace: %s", helmNS)
	log.Printf("e2e-helm: reuse existing operator install: %v", useExistingOperator)

	// Finish also runs after a failed setup. On persistent EKS only remove
	// namespaces successfully created by this installation.
	eks := os.Getenv("E2E_RUNTIME") == "eks"
	created := map[string]*corev1.Namespace{}
	var installAttempted, uninstallFailed, cleanupFailed bool
	testEnv.Setup(
		// Ensure the operator namespace is clean before installing.
		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			if useExistingOperator {
				log.Printf("Reusing existing operator namespace: %s", helmNS)
				return ctx, nil
			}
			log.Printf("Ensuring clean operator namespace: %s", helmNS)
			client := cfg.Client()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: helmNS}}
			if eks {
				return ctx, nil // Require a successful Create below instead of adopting the namespace.
			}
			if err := client.Resources().Get(ctx, helmNS, "", ns); err == nil {
				log.Printf("Deleting existing namespace %s", helmNS)
				_ = client.Resources().Delete(ctx, ns)
				for i := 0; i < 60; i++ {
					if err := client.Resources().Get(ctx, helmNS, "", ns); apierrors.IsNotFound(err) {
						log.Printf("Namespace %s deleted", helmNS)
						break
					} else if i == 59 {
						return ctx, fmt.Errorf("timeout waiting for namespace %s deletion", helmNS)
					}
					time.Sleep(1 * time.Second)
				}
			}
			return ctx, nil
		},
		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			if useExistingOperator {
				return ctx, nil
			}
			if eks {
				ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: helmNS}}
				if err := cfg.Client().Resources().Create(ctx, ns); err != nil {
					return ctx, fmt.Errorf("creating EKS operator namespace: %w", err)
				}
				created[helmNS] = ns
				return ctx, nil
			}
			return envfuncs.CreateNamespace(helmNS)(ctx, cfg)
		},

		// Pre-create all watched namespaces so the Helm chart can create
		// Role/RoleBinding in them during install.
		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			client := cfg.Client()
			for _, ns := range strings.Split(watchedNamespaces, ",") {
				watched := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
				if err := client.Resources().Create(ctx, watched); err != nil {
					if !apierrors.IsAlreadyExists(err) || (eks && !useExistingOperator) {
						return ctx, fmt.Errorf("failed to create watched namespace %s: %w", ns, err)
					}
				} else {
					created[ns] = watched
				}
				log.Printf("Watched namespace ready: %s", ns)
			}
			return ctx, nil
		},

		// Change working directory to the repo root (same pattern as test/e2e).
		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			if err := os.Chdir("../.."); err != nil {
				return ctx, fmt.Errorf("failed to chdir to repo root: %w", err)
			}
			wd, _ := os.Getwd()
			log.Printf("Working directory: %s", wd)
			return ctx, nil
		},

		// Install the operator via Helm in namespace-scoped mode.
		// scope.type=namespace  → Role/RoleBinding per watched namespace (no ClusterRole)
		// metrics.secure=false  → HTTP :8080 (ClusterRole for TokenReview not available)
		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			if useExistingOperator {
				log.Printf("Reusing existing operator installation in namespace %s", helmNS)
				return ctx, nil
			}
			log.Printf("Installing operator via Helm (scope=namespace, metrics.secure=false)...")

			// EKS uses the read-only suite boundary check. Adopt empty retained
			// definitions without stripping finalizers or deleting cluster-wide RBAC.
			if !eks {
				if err := resetMarkLogicCRDsForHelmInstall(); err != nil {
					return ctx, err
				}

				if err := cleanupClusterScopedRBACArtifacts(); err != nil {
					return ctx, err
				}
			}

			resources := cfg.Client().Resources()
			if err := apiextensionsv1.AddToScheme(resources.GetScheme()); err != nil {
				return ctx, err
			}
			if err := marklogicv1.AddToScheme(resources.GetScheme()); err != nil {
				return ctx, err
			}

			args := []string{
				"upgrade", "--install", helmRelease, helmChart,
				"--namespace", helmNS,
				"--create-namespace",
				"--set", "scope.type=namespace",
				"--set", fmt.Sprintf("scope.watchNamespaces=%s", strings.ReplaceAll(watchedNamespaces, ",", "\\,")),
				"--set", "metrics.secure=false",
				"--wait",
				"--timeout", "3m",
			}
			if dockerImage != "" {
				// Reject shell metacharacters before incorporating the env var into args.
				if strings.ContainsAny(dockerImage, ";|&$`(){}[]<>") {
					return ctx, fmt.Errorf("E2E_DOCKER_IMAGE contains invalid characters: %s", dockerImage)
				}
				// Split on the last ':' that appears after the last '/' so that registry
				// ports (e.g. registry:5000/repo/image:tag) are handled correctly.
				repo := dockerImage
				tag := ""
				if idx := strings.LastIndex(dockerImage, ":"); idx > strings.LastIndex(dockerImage, "/") {
					repo = dockerImage[:idx]
					tag = dockerImage[idx+1:]
				}
				args = append(args, "--set", "controllerManager.manager.image.repository="+repo)
				if tag != "" {
					args = append(args, "--set", "controllerManager.manager.image.tag="+tag)
				}
				// EKS pulls a unique build tag from ECR. Only Minikube preloads the image.
				if !eks {
					args = append(args, "--set", "controllerManager.manager.image.pullPolicy=Never")
				}
				// The chart's fixed reloader tag does not exist for a locally built operator image, so use
				// the operator image's tag (empty falls back to the chart's operator tag). The repository
				// still comes from the chart's default <image.repository>:<haproxyReloaderTag>.
				args = append(args, "--set", "controllerManager.manager.haproxyReloaderTag="+tag)
			}

			if eks {
				template := exec.CommandContext(ctx, "helm", "template", helmRelease, helmChart,
					"--namespace", helmNS, "--show-only", "templates/marklogiccluster-crd.yaml",
					"--show-only", "templates/marklogicgroup-crd.yaml")
				out, err := template.Output()
				if err != nil {
					return ctx, fmt.Errorf("rendering fresh Helm CRDs: %w", err)
				}
				expected, err := testutils.DecodeMarkLogicCRDs(string(out))
				if err != nil {
					return ctx, err
				}
				for _, ns := range created {
					if err := testutils.CheckEKSNamespace(ctx, resources.GetControllerRuntimeClient(), ns); err != nil {
						return ctx, err
					}
				}
				if err := testutils.AdoptEmptyMarkLogicCRDs(ctx, resources.GetControllerRuntimeClient(), helmRelease, helmNS, expected, 2*time.Minute); err != nil {
					return ctx, err
				}
			}
			installAttempted = true
			// #nosec G204 — fixed args are package constants; E2E_DOCKER_IMAGE is validated above
			cmd := exec.Command("helm", args...)
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				return ctx, fmt.Errorf("helm install failed: %w", err)
			}
			log.Printf("Helm install succeeded")
			return ctx, nil
		},

		// Wait for the operator Deployment to be available.
		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			log.Println("Waiting for operator deployment to be available...")
			client := cfg.Client()
			if err := wait.For(
				conditions.New(client.Resources()).DeploymentConditionMatch(
					&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
						Name:      "marklogic-operator-controller-manager",
						Namespace: helmNS,
					}},
					appsv1.DeploymentAvailable,
					corev1.ConditionTrue,
				),
				wait.WithTimeout(3*time.Minute),
				wait.WithInterval(5*time.Second),
			); err != nil {
				return ctx, fmt.Errorf("operator deployment not available: %w", err)
			}
			if eks {
				if err := testutils.CheckEKSOperatorImage(ctx, client, helmNS, dockerImage); err != nil {
					return ctx, err
				}
			}
			log.Println("Operator deployment is available")
			return ctx, nil
		},
	)

	testEnv.Finish(
		// Uninstall the Helm release.
		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			if useExistingOperator || (eks && created[helmNS] == nil) {
				return ctx, nil
			}
			if eks {
				if !installAttempted {
					return ctx, nil
				}
				if err := testutils.CheckEKSNamespace(ctx, cfg.Client().Resources().GetControllerRuntimeClient(), created[helmNS]); err != nil {
					uninstallFailed = true
					log.Printf("Refusing Helm uninstall in unverified namespace %s", helmNS)
					return ctx, nil
				}
			}
			log.Printf("Uninstalling Helm release %s", helmRelease)
			// #nosec G204 — helmRelease and helmNS are package constants
			cmd := exec.Command("helm", "uninstall", helmRelease, "--namespace", helmNS, "--ignore-not-found")
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				uninstallFailed = true
				log.Printf("Warning: helm uninstall failed: %v", err)
			}
			return ctx, nil
		},
		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			if useExistingOperator || (eks && created[helmNS] == nil) {
				return ctx, nil
			}
			if eks && uninstallFailed {
				log.Printf("Preserving EKS namespace %s and release metadata after failed uninstall", helmNS)
				return ctx, nil
			}
			if eks {
				if err := testutils.DeleteEKSNamespace(ctx, cfg.Client().Resources().GetControllerRuntimeClient(), created[helmNS]); err != nil {
					cleanupFailed = true
					log.Printf("Operator namespace cleanup failed: %v", err)
				}
				return ctx, nil
			}
			return envfuncs.DeleteNamespace(helmNS)(ctx, cfg)
		},

		// Delete all watched namespaces created during Setup.
		func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
			if useExistingOperator {
				return ctx, nil
			}
			client := cfg.Client()
			for _, ns := range strings.Split(watchedNamespaces, ",") {
				if eks {
					if created[ns] != nil {
						if err := testutils.DeleteEKSNamespace(ctx, client.Resources().GetControllerRuntimeClient(), created[ns]); err != nil {
							cleanupFailed = true
							log.Printf("Watched namespace cleanup failed: %v", err)
						}
					}
					continue
				}
				if err := client.Resources().Delete(ctx, &corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: ns},
				}); err != nil && !apierrors.IsNotFound(err) {
					log.Printf("Warning: failed to delete watched namespace %s: %v", ns, err)
				}
			}
			return ctx, nil
		},
	)

	exitCode := testEnv.Run(m)
	if eks && (uninstallFailed || cleanupFailed) {
		exitCode = 1
	}
	printTestSummary()
	os.Exit(exitCode)
}

func resetMarkLogicCRDsForHelmInstall() error {
	crds := []string{
		"marklogicclusters.marklogic.progress.com",
		"marklogicgroups.marklogic.progress.com",
	}

	for _, crd := range crds {
		if err := clearMarkLogicCustomResourcesForCRD(crd); err != nil {
			return err
		}

		patchCmd := exec.Command("kubectl", "--request-timeout=20s", "patch", "crd", crd, "--type=merge", "-p", `{"metadata":{"finalizers":[]}}`)
		if patchOut, err := patchCmd.CombinedOutput(); err != nil && !strings.Contains(string(patchOut), "NotFound") {
			return fmt.Errorf("failed patching CRD finalizers for %s: %w: %s", crd, err, strings.TrimSpace(string(patchOut)))
		}

		deleteCmd := exec.Command("kubectl", "--request-timeout=20s", "delete", "crd", crd, "--ignore-not-found", "--wait=false")
		if deleteOut, err := deleteCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("failed deleting CRD %s: %w: %s", crd, err, strings.TrimSpace(string(deleteOut)))
		}
	}

	deadline := time.Now().Add(2 * time.Minute)
	escalated := false
	for {
		remaining := make([]string, 0)
		for _, crd := range crds {
			checkCmd := exec.Command("kubectl", "--request-timeout=20s", "get", "crd", crd, "-o", "name", "--ignore-not-found")
			checkOut, err := checkCmd.CombinedOutput()
			if err != nil {
				return fmt.Errorf("failed checking CRD %s during reset: %w: %s", crd, err, strings.TrimSpace(string(checkOut)))
			}
			if strings.TrimSpace(string(checkOut)) != "" {
				remaining = append(remaining, crd)
			}
		}

		if len(remaining) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			if !escalated {
				log.Printf("CRD reset is still pending, forcing finalizer cleanup for: %s", strings.Join(remaining, ", "))
				for _, crd := range remaining {
					_ = clearMarkLogicCustomResourcesForCRD(crd)

					patchCmd := exec.Command("kubectl", "--request-timeout=20s", "patch", "crd", crd, "--type=merge", "-p", `{"metadata":{"finalizers":[]}}`)
					if patchOut, err := patchCmd.CombinedOutput(); err != nil && !strings.Contains(string(patchOut), "NotFound") {
						log.Printf("Warning: failed force-patching CRD finalizers for %s: %v: %s", crd, err, strings.TrimSpace(string(patchOut)))
					}

					forceCmd := exec.Command("kubectl", "--request-timeout=20s", "delete", "crd", crd, "--ignore-not-found", "--force", "--grace-period=0", "--wait=false")
					if forceOut, err := forceCmd.CombinedOutput(); err != nil {
						log.Printf("Warning: failed force-deleting CRD %s: %v: %s", crd, err, strings.TrimSpace(string(forceOut)))
					}
				}
				escalated = true
				deadline = time.Now().Add(2 * time.Minute)
				continue
			}
			return fmt.Errorf("timeout waiting for CRD reset before Helm install: %s", strings.Join(remaining, ", "))
		}

		time.Sleep(2 * time.Second)
	}
}

func clearMarkLogicCustomResourcesForCRD(crd string) error {
	listCmd := exec.Command("kubectl", "--request-timeout=20s", "get", crd, "-A", "--ignore-not-found", "-o", `jsonpath={range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}`)
	listOut, err := listCmd.CombinedOutput()
	if err != nil {
		out := string(listOut)
		if strings.Contains(out, "the server doesn't have a resource type") || strings.Contains(out, "the server could not find the requested resource") {
			return nil
		}
		return fmt.Errorf("failed listing custom resources for %s: %w: %s", crd, err, strings.TrimSpace(string(listOut)))
	}

	for _, nsName := range strings.Fields(string(listOut)) {
		parts := strings.SplitN(strings.TrimSpace(nsName), "/", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			continue
		}

		patchCmd := exec.Command("kubectl", "--request-timeout=20s", "patch", crd, parts[1], "-n", parts[0], "--type=merge", "-p", `{"metadata":{"finalizers":[]}}`)
		if patchOut, err := patchCmd.CombinedOutput(); err != nil && !strings.Contains(string(patchOut), "NotFound") {
			return fmt.Errorf("failed patching finalizers for %s %s/%s: %w: %s", crd, parts[0], parts[1], err, strings.TrimSpace(string(patchOut)))
		}

		deleteCmd := exec.Command("kubectl", "--request-timeout=20s", "delete", crd, parts[1], "-n", parts[0], "--ignore-not-found", "--wait=false")
		if deleteOut, err := deleteCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("failed deleting %s %s/%s: %w: %s", crd, parts[0], parts[1], err, strings.TrimSpace(string(deleteOut)))
		}
	}

	return nil
}

func cleanupClusterScopedRBACArtifacts() error {
	clusterRoles := []string{
		"marklogic-operator-manager-role",
		"marklogic-operator-metrics-auth-role",
		"marklogic-operator-metrics-reader",
	}
	clusterRoleBindings := []string{
		"marklogic-operator-manager-rolebinding",
		"marklogic-operator-metrics-auth-rolebinding",
	}

	for _, name := range clusterRoleBindings {
		log.Printf("Ensuring stale ClusterRoleBinding %s is removed", name)
		deleteCmd := exec.Command("kubectl", "--request-timeout=20s", "delete", "clusterrolebinding", name, "--ignore-not-found")
		deleteOut, err := deleteCmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("failed deleting ClusterRoleBinding %s: %w: %s", name, err, strings.TrimSpace(string(deleteOut)))
		}
	}

	for _, name := range clusterRoles {
		log.Printf("Ensuring stale ClusterRole %s is removed", name)
		deleteCmd := exec.Command("kubectl", "--request-timeout=20s", "delete", "clusterrole", name, "--ignore-not-found")
		deleteOut, err := deleteCmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("failed deleting ClusterRole %s: %w: %s", name, err, strings.TrimSpace(string(deleteOut)))
		}
	}

	return nil
}
