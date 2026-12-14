// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func clusterClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, marklogicv1.AddToScheme, apiextensionsv1.AddToScheme, rbacv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetUID() == "" {
				obj.SetUID(types.UID("uid-" + obj.GetName()))
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
}

func TestEmptyMarkLogicCRDs(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"marklogicgroups", "marklogicclusters"} {
		for _, scenario := range []string{"absent", "retained", "terminating", "in use", "get failed", "list failed"} {
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				d := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: kind + ".marklogic.progress.com", Finalizers: []string{"example.com/hold"}}}
				c := clusterClient(t)
				if scenario != "absent" {
					if err := c.Create(ctx, d); err != nil {
						t.Fatal(err)
					}
				}
				var faults interceptor.Funcs
				switch scenario {
				case "terminating":
					if err := c.Delete(ctx, d); err != nil {
						t.Fatal(err)
					}
				case "in use":
					var cr client.Object = &marklogicv1.MarklogicCluster{}
					if kind == "marklogicgroups" {
						cr = &marklogicv1.MarklogicGroup{}
					}
					cr.SetNamespace("outside-test")
					cr.SetName("existing")
					if err := c.Create(ctx, cr); err != nil {
						t.Fatal(err)
					}
				case "get failed":
					faults.Get = func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						return errors.New("get failed")
					}
				case "list failed":
					faults.List = func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						return errors.New("list failed")
					}
				}
				err := WaitForEmptyMarkLogicCRDs(ctx, interceptor.NewClient(c, faults), 100*time.Millisecond)
				wantOK := scenario == "absent" || scenario == "retained"
				if (err == nil) != wantOK {
					t.Fatalf("allowed=%v err=%v", wantOK, err)
				}
				if strings.HasSuffix(scenario, "failed") && !strings.Contains(err.Error(), scenario) {
					t.Fatalf("lost query error: %v", err)
				}
				if scenario != "absent" {
					if err := c.Get(ctx, client.ObjectKeyFromObject(d), d); err != nil || len(d.Finalizers) != 1 {
						t.Fatalf("changed definition: %v", err)
					}
				}
			})
		}
	}
}

func TestEKSClusterInstallCleanup(t *testing.T) {
	ctx := context.Background()
	const namespace = "marklogic-operator-system"
	for _, scenario := range []string{"existing namespace", "existing role", "setup failed", "success", "replaced role"} {
		t.Run(scenario, func(t *testing.T) {
			var run EKSClusterInstall
			c := clusterClient(t)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			roles := clusterRBAC()
			var existing client.Object
			switch scenario {
			case "existing namespace":
				existing = ns
			case "existing role":
				existing = roles[0]
			}
			if existing != nil {
				if err := c.Create(ctx, existing); err != nil {
					t.Fatal(err)
				}
				if err := run.Start(ctx, c, namespace); err == nil {
					t.Fatal("accepted existing install")
				}
				if err := run.Cleanup(ctx, c); err != nil {
					t.Fatal(err)
				}
				if err := c.Get(ctx, client.ObjectKeyFromObject(existing), existing); err != nil {
					t.Fatal("removed existing object")
				}
				return
			}
			if err := run.Start(ctx, c, namespace); err != nil {
				t.Fatal(err)
			}
			if scenario != "setup failed" {
				for _, role := range roles {
					if err := c.Create(ctx, role); err != nil {
						t.Fatal(err)
					}
				}
				if err := run.RecordRBAC(ctx, c); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "replaced role" {
				replacement := roles[0]
				if err := c.Delete(ctx, replacement); err != nil {
					t.Fatal(err)
				}
				replacement.SetUID("new")
				replacement.SetResourceVersion("")
				if err := c.Create(ctx, replacement); err != nil {
					t.Fatal(err)
				}
				var guarded bool
				guardedClient := interceptor.NewClient(c, interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					options := (&client.DeleteOptions{}).ApplyOptions(opts)
					guarded = options.Preconditions != nil && options.Preconditions.UID != nil && *options.Preconditions.UID == obj.GetUID() && obj.GetUID() != "new"
					return errors.New("precondition failed")
				}})
				if err := run.Cleanup(ctx, guardedClient); err == nil || !guarded {
					t.Fatalf("missing UID guard: %v", err)
				}
				return
			}
			if err := run.Cleanup(ctx, c); err != nil {
				t.Fatal(err)
			}
			for _, obj := range append(roles, ns) {
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
					t.Fatalf("cleanup left %s: %v", obj.GetName(), err)
				}
			}
		})
	}
}

func TestAdoptEmptyMarkLogicCRDs(t *testing.T) {
	for _, scenario := range []string{"fresh", "empty", "busy second definition", "concurrent update"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			c := clusterClient(t)
			var definitions []*apiextensionsv1.CustomResourceDefinition
			if scenario != "fresh" {
				for _, name := range []string{"marklogicclusters", "marklogicgroups"} {
					d := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name + ".marklogic.progress.com", Annotations: map[string]string{"helm.sh/resource-policy": "keep"}}}
					if err := c.Create(ctx, d); err != nil {
						t.Fatal(err)
					}
					definitions = append(definitions, d)
				}
			}
			if scenario == "busy second definition" {
				if err := c.Create(ctx, &marklogicv1.MarklogicGroup{ObjectMeta: metav1.ObjectMeta{Name: "occupied", Namespace: "other"}}); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "concurrent update" {
				c = interceptor.NewClient(c, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
					d := definitions[0].DeepCopy()
					d.Annotations["other"] = "owner"
					if err := c.Update(ctx, d); err != nil {
						t.Fatal(err)
					}
					return c.Patch(ctx, obj, p, opts...)
				}})
			}
			err := AdoptEmptyMarkLogicCRDs(ctx, c, "operator", "test", 100*time.Millisecond)
			if (err == nil) != (scenario == "fresh" || scenario == "empty") {
				t.Fatalf("unexpected adoption result: %v", err)
			}
			for _, d := range definitions {
				got := &apiextensionsv1.CustomResourceDefinition{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(d), got); err != nil {
					t.Fatal(err)
				}
				if got.UID != d.UID || got.Annotations["helm.sh/resource-policy"] != "keep" {
					t.Fatal("replaced definition or lost retention annotation")
				}
				adopted := got.Labels["app.kubernetes.io/managed-by"] == "Helm" && got.Annotations["meta.helm.sh/release-name"] == "operator" && got.Annotations["meta.helm.sh/release-namespace"] == "test"
				if adopted != (scenario == "empty") {
					t.Fatal("unexpected ownership change")
				}
			}
		})
	}
}
