package utils

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestVACOptionsFromEnvironment(t *testing.T) {
	for _, test := range []struct {
		name, key, value string
		wantError        bool
	}{
		{name: "defaults"},
		{name: "custom timeout", key: "E2E_VAC_TIMEOUT", value: "45m"},
		{name: "invalid timeout", key: "E2E_VAC_TIMEOUT", value: "invalid", wantError: true},
		{name: "negative timeout", key: "E2E_VAC_TIMEOUT", value: "-1m", wantError: true},
		{name: "missing storage class", key: "E2E_VAC_STORAGE_CLASS", wantError: true},
		{name: "identical classes", key: "E2E_VAC_PERFORMANCE_CLASS", value: "standard", wantError: true},
		{name: "invalid size", key: "E2E_VAC_SIZE", value: "invalid", wantError: true},
		{name: "zero size", key: "E2E_VAC_SIZE", value: "0", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("E2E_VAC_STORAGE_CLASS", "gp3")
			t.Setenv("E2E_VAC_STANDARD_CLASS", "standard")
			t.Setenv("E2E_VAC_PERFORMANCE_CLASS", "performance")
			t.Setenv("E2E_VAC_SIZE", "")
			t.Setenv("E2E_VAC_TIMEOUT", "")
			if test.key != "" {
				t.Setenv(test.key, test.value)
			}
			options, err := VACOptionsFromEnvironment("vac-test", "marklogic:test", "admin", "test-password")
			if (err != nil) != test.wantError {
				t.Fatalf("error = %v, wantError = %v", err, test.wantError)
			}
			if !test.wantError && test.key == "" && (options.Size != "20Gi" || options.Timeout != 15*time.Minute) {
				t.Fatalf("unexpected defaults: size=%s timeout=%s", options.Size, options.Timeout)
			}
		})
	}
}

func TestVACProgressRequiresCurrentGeneration(t *testing.T) {
	for _, test := range []struct {
		name                string
		progressGeneration  int64
		conditionGeneration int64
		state               marklogicv1.VolumeAttributesClassState
		conditionStatus     metav1.ConditionStatus
		wantError           bool
	}{
		{"current success", 2, 2, marklogicv1.VolumeAttributesClassCompleted, metav1.ConditionTrue, false},
		{"stale progress", 1, 2, marklogicv1.VolumeAttributesClassCompleted, metav1.ConditionTrue, true},
		{"stale condition", 2, 1, marklogicv1.VolumeAttributesClassCompleted, metav1.ConditionTrue, true},
		{"pending", 2, 2, marklogicv1.VolumeAttributesClassPending, metav1.ConditionTrue, true},
		{"failed condition", 2, 2, marklogicv1.VolumeAttributesClassCompleted, metav1.ConditionFalse, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			storage := &marklogicv1.StorageStatus{VolumeAttributesClass: &marklogicv1.VolumeAttributesClassStatus{ObservedGeneration: test.progressGeneration, State: test.state}}
			conditions := []metav1.Condition{{Type: "StorageAttributesSynced", ObservedGeneration: test.conditionGeneration, Status: test.conditionStatus}}
			if err := vacProgressCurrent(2, storage, conditions); (err != nil) != test.wantError {
				t.Fatalf("error = %v, wantError = %v", err, test.wantError)
			}
		})
	}
	if err := vacProgressCurrent(2, nil, nil); err == nil {
		t.Fatal("missing progress was accepted as completion")
	}
}

func TestVACSnapshotsStable(t *testing.T) {
	makeSnapshot := func() vacSnapshot {
		return vacSnapshot{
			set: &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{UID: "set"}},
			pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod"}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "marklogic-server"}}}},
			claims: map[string]*corev1.PersistentVolumeClaim{"datadir": {
				ObjectMeta: metav1.ObjectMeta{UID: "claim"}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "volume"},
				Status: corev1.PersistentVolumeClaimStatus{Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")}},
			}},
			volumes: map[string]*corev1.PersistentVolume{"datadir": {ObjectMeta: metav1.ObjectMeta{UID: "volume"}}},
		}
	}
	for _, test := range []struct {
		name      string
		mutate    func(*vacSnapshot)
		untouched bool
		wantError bool
	}{
		{name: "unchanged", mutate: func(*vacSnapshot) {}},
		{name: "operation token allowed", mutate: func(snapshot *vacSnapshot) {
			snapshot.claims["datadir"].Annotations = map[string]string{"marklogic.progress.com/storage-operation-id": "operation"}
		}},
		{name: "VAC change allowed", mutate: func(snapshot *vacSnapshot) {
			value := "performance"
			snapshot.claims["datadir"].Spec.VolumeAttributesClassName = &value
		}},
		{name: "untargeted VAC change rejected", untouched: true, wantError: true, mutate: func(snapshot *vacSnapshot) {
			value := "performance"
			snapshot.claims["datadir"].Spec.VolumeAttributesClassName = &value
		}},
		{name: "Pod replacement", wantError: true, mutate: func(snapshot *vacSnapshot) { snapshot.pod.UID = "replacement" }},
		{name: "container restart", wantError: true, mutate: func(snapshot *vacSnapshot) { snapshot.pod.Status.ContainerStatuses[0].RestartCount++ }},
		{name: "claim replacement", wantError: true, mutate: func(snapshot *vacSnapshot) { snapshot.claims["datadir"].UID = "replacement" }},
		{name: "capacity change", wantError: true, mutate: func(snapshot *vacSnapshot) {
			snapshot.claims["datadir"].Status.Capacity[corev1.ResourceStorage] = resource.MustParse("3Gi")
		}},
		{name: "unrelated annotation", wantError: true, mutate: func(snapshot *vacSnapshot) {
			snapshot.claims["datadir"].Annotations = map[string]string{"unexpected": "change"}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			before, after := makeSnapshot(), makeSnapshot()
			test.mutate(&after)
			var untouched []string
			if test.untouched {
				untouched = []string{"datadir"}
			}
			if err := vacSnapshotsStable(before, after, untouched...); (err != nil) != test.wantError {
				t.Fatalf("error = %v, wantError = %v", err, test.wantError)
			}
		})
	}
}

func TestVACCoreFeatures(t *testing.T) {
	features := VACCoreFeatures(VACOptions{})
	if len(features) != 2 {
		t.Fatalf("got %d VAC scenarios, expected 2", len(features))
	}
	names := map[string]bool{}
	for _, feature := range features {
		if names[feature.Name()] {
			t.Fatalf("duplicate VAC scenario: %s", feature.Name())
		}
		names[feature.Name()] = true
	}
}

func TestEKSClusterVACNamespace(t *testing.T) {
	t.Setenv("E2E_RUNTIME", "eks")
	for _, scenario := range []string{"shared", "keep", "conflict", "denied", "missing UID", "lost", "replacement", "terminating"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("E2E_VAC_KEEP_RESOURCES", strconv.FormatBool(scenario == "keep"))
			base := clusterClient(t)
			options := VACOptions{Namespace: "ml-vac"}
			if scenario == "conflict" {
				if err := base.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: options.Namespace}}); err != nil {
					t.Fatal(err)
				}
			}
			creates, deletes := 0, 0
			c := interceptor.NewClient(base, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					creates++
					if scenario == "denied" {
						return apierrors.NewForbidden(corev1.Resource("namespaces"), obj.GetName(), errors.New("denied"))
					}
					if scenario == "missing UID" {
						return nil
					}
					return c.Create(ctx, obj, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					switch scenario {
					case "lost":
						return apierrors.NewNotFound(corev1.Resource("namespaces"), key.Name)
					case "replacement":
						obj.SetUID("replacement")
					case "terminating":
						now := metav1.Now()
						obj.SetDeletionTimestamp(&now)
					}
					return nil
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					p := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
					if obj.GetName() != options.Namespace || p == nil || p.UID == nil || *p.UID != "uid-ml-vac" {
						t.Fatal("delete did not target the created namespace UID")
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			rejected := scenario == "conflict" || scenario == "denied" || scenario == "missing UID"
			t.Run("parent", func(t *testing.T) {
				err := options.CreateEKSClusterNamespace(t, c)
				if (err != nil) != rejected {
					t.Fatalf("unexpected create result: %v", err)
				}
				if rejected {
					return
				}
				if scenario == "lost" || scenario == "replacement" || scenario == "terminating" {
					if err := options.checkNamespace(t.Context(), c); err == nil {
						t.Fatal("accepted a lost, replaced or terminating namespace")
					}
					return
				}
				for _, feature := range VACCoreFeatures(options) {
					t.Run(feature.Name(), func(t *testing.T) {
						if err := options.checkNamespace(t.Context(), c); err != nil {
							t.Fatal(err)
						}
						run := &vacRun{t: t, options: options, client: c}
						run.cleanup()
						if deletes != 0 {
							t.Fatal("per-case cleanup removed the shared namespace")
						}
					})
				}
			})
			wantDeletes := 1
			if rejected || scenario == "keep" {
				wantDeletes = 0
			}
			if creates != 1 || deletes != wantDeletes {
				t.Fatalf("got %d creates and %d deletes, want 1 and %d", creates, deletes, wantDeletes)
			}
		})
	}
}

func TestVACWatchedNamespaceOwnership(t *testing.T) {
	t.Setenv("E2E_RUNTIME", "eks")
	c := clusterClient(t)
	options := VACOptions{Namespace: "ml-ns-vac"}
	if err := options.CreateEKSClusterNamespace(t, c); err == nil {
		t.Fatal("cluster fixture claimed a watched namespace")
	}
	if err := options.checkNamespace(t.Context(), c); !apierrors.IsNotFound(err) {
		t.Fatalf("expected missing Helm namespace to stop EKS setup: %v", err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: options.Namespace}}
	if err := c.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	if err := options.checkNamespace(t.Context(), c); err != nil || options.ownedNamespace != nil {
		t.Fatalf("expected to reuse Helm namespace without claiming it: %v", err)
	}
	t.Setenv("E2E_RUNTIME", "minikube")
	if err := (VACOptions{Namespace: "ml-vac"}).checkNamespace(t.Context(), c); err != nil {
		t.Fatalf("local VAC setup could not create its namespace: %v", err)
	}
}

func TestVACCleanupFailurePreservesNamespace(t *testing.T) {
	const child = "ML_VAC_CLEANUP_FAILURE_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestVACCleanupFailurePreservesNamespace$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "did not stop; retaining its PVCs") ||
			!strings.Contains(string(out), "delete owned test PVC") || strings.Count(string(out), "namespace and claim preserved") != 2 {
			t.Fatalf("missing cleanup failure or retention: %v\n%s", err, out)
		}
		return
	}

	t.Setenv("E2E_RUNTIME", "eks")
	t.Setenv("E2E_VAC_KEEP_RESOURCES", "false")
	for _, scenario := range []string{"cannot verify pod shutdown", "PVC delete denied"} {
		t.Run(scenario, func(t *testing.T) {
			options := VACOptions{Namespace: "ml-vac"}
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: options.Namespace, UID: "claim"}}
			base := clusterClient(t, pvc)
			c := interceptor.NewClient(base, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*corev1.PodList); ok {
						return errors.New("unable to verify Pod shutdown")
					}
					return c.List(ctx, list, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); ok && scenario == "PVC delete denied" {
						return errors.New("denied")
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			t.Run("parent", func(t *testing.T) {
				if err := options.CreateEKSClusterNamespace(t, c); err != nil {
					t.Fatal(err)
				}
				run := &vacRun{t: t, options: options, client: c, prefix: "vac-test", claims: map[string]types.UID{pvc.Name: pvc.UID}}
				if scenario == "cannot verify pod shutdown" {
					run.fixtures = []vacFixture{{uid: "group", groups: []string{"vac-test"}}}
				}
				run.cleanup()
			})
			if options.checkNamespace(t.Context(), c) == nil && c.Get(t.Context(), client.ObjectKeyFromObject(pvc), pvc) == nil {
				t.Log("namespace and claim preserved")
			}
		})
	}
}
