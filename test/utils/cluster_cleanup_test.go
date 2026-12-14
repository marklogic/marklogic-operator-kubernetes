// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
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
	return fake.NewClientBuilder().WithScheme(scheme).WithReturnManagedFields().WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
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
		for _, scenario := range []string{"absent", "retained", "terminating", "in use", "get failed", "list failed", "not discoverable"} {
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
				case "list failed", "not discoverable":
					faults.List = func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						if scenario == "not discoverable" {
							return &meta.NoKindMatchError{}
						}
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

func retainedCRDs() []*apiextensionsv1.CustomResourceDefinition {
	var defs []*apiextensionsv1.CustomResourceDefinition
	for i, name := range marklogicCRDs {
		kind := []string{"MarklogicCluster", "MarklogicGroup"}[i]
		d := &apiextensionsv1.CustomResourceDefinition{
			TypeMeta: metav1.TypeMeta{APIVersion: "apiextensions.k8s.io/v1", Kind: "CustomResourceDefinition"},
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name),
				Annotations: map[string]string{"helm.sh/resource-policy": "keep", releaseName: "mlop-upg-cluster-old", releaseNamespace: "mlop-upg-cluster-old", "untouched": "yes"},
				Labels:      map[string]string{managedBy: "Helm"}},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{
				Group: "marklogic.progress.com", Scope: apiextensionsv1.NamespaceScoped,
				Names:    apiextensionsv1.CustomResourceDefinitionNames{Kind: kind, Plural: strings.Split(name, ".")[0]},
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true}},
			},
			Status: apiextensionsv1.CustomResourceDefinitionStatus{StoredVersions: []string{"v1"}, Conditions: []apiextensionsv1.CustomResourceDefinitionCondition{
				{Type: apiextensionsv1.NamesAccepted, Status: apiextensionsv1.ConditionTrue},
				{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue},
			}},
		}
		defs = append(defs, d)
	}
	return defs
}

func renderedCRDs(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, d := range retainedCRDs() {
		data, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "---\n%s\n", data)
	}
	return b.String()
}

func TestCRDSnapshotPreservesWireFields(t *testing.T) {
	// Explicit fields keep this snapshot out of controller-gen discovery.
	want := MarkLogicCRD{
		APIVersion: "apiextensions.k8s.io/v1",
		Kind:       "CustomResourceDefinition",
		ObjectMeta: metav1.ObjectMeta{Name: marklogicCRDs[0], UID: "original", ResourceVersion: "17"},
	}
	raw := fmt.Sprintf(`{"apiVersion":"%s","kind":"%s","metadata":{"name":"%s","uid":"original","resourceVersion":"17"},"spec":{"futureField":{"nested":true}}}`, want.APIVersion, want.Kind, want.Name)
	var got MarkLogicCRD
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got.APIVersion != want.APIVersion || got.Kind != want.Kind || got.Name != want.Name ||
		got.UID != want.UID || got.ResourceVersion != want.ResourceVersion {
		t.Fatal("CRD snapshot lost its API identity or metadata")
	}
	if field, ok := got.Spec["futureField"].(map[string]any); !ok || field["nested"] != true {
		t.Fatal("CRD snapshot lost an unknown spec field")
	}
}

func TestAdoptEmptyMarkLogicCRDs(t *testing.T) {
	target, err := DecodeMarkLogicCRDs(renderedCRDs(t))
	if err != nil {
		t.Fatal(err)
	}
	for scenario, wantPatches := range map[string]int{
		"absent": 0, "single": 0, "foreign": 0, "mixed owners": 0, "unknown manager": 0, "wrong schema": 0,
		"unready": 0, "busy second": 0, "empty": 2, "kustomize": 2, "first conflict": 1, "first lost response": 1,
		"second conflict": 3, "kustomize conflict": 3, "second lost response": 2, "changed before rollback": 2,
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			defs := retainedCRDs()
			switch scenario {
			case "absent":
				defs = nil
			case "single":
				defs = defs[:1]
			case "foreign":
				for _, d := range defs {
					d.Annotations[releaseName] = "foreign"
				}
			case "mixed owners":
				defs[1].Annotations[releaseName] = "marklogic-operator"
				defs[1].Annotations[releaseNamespace] = "marklogic-operator-system"
			case "wrong schema":
				defs[1].Spec.Versions[0].Deprecated = true
			case "unready":
				defs[1].Status.Conditions = nil
			case "kustomize", "kustomize conflict", "unknown manager":
				for _, d := range defs {
					d.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationApply, FieldsType: "FieldsV1", APIVersion: "apiextensions.k8s.io/v1", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:versions":{}}}`)}}}
					if scenario == "unknown manager" {
						d.ManagedFields[0].Manager = "someone"
						continue
					}
					delete(d.Annotations, releaseName)
					delete(d.Annotations, releaseNamespace)
					d.Labels = nil
				}
			}
			var objects []client.Object
			for _, d := range defs {
				objects = append(objects, d)
			}
			c := clusterClient(t, objects...)
			if scenario == "busy second" {
				if err := c.Create(ctx, &marklogicv1.MarklogicGroup{ObjectMeta: metav1.ObjectMeta{Name: "outside", Namespace: "other"}}); err != nil {
					t.Fatal(err)
				}
			}
			patches := 0
			guarded := interceptor.NewClient(c, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				patches++
				body, err := p.Data(obj)
				var patch map[string]metav1.ObjectMeta
				if err != nil || json.Unmarshal(body, &patch) != nil || len(patch) != 1 || patch["metadata"].UID != types.UID("uid-"+obj.GetName()) || patch["metadata"].ResourceVersion == "" {
					t.Fatal("missing metadata-only identity preconditions")
				}
				if scenario == "first conflict" && patches == 1 || (scenario == "second conflict" || scenario == "kustomize conflict") && patches == 2 {
					return errors.New("conflict")
				}
				if scenario == "changed before rollback" && patches == 2 {
					d := &apiextensionsv1.CustomResourceDefinition{}
					if err := c.Get(ctx, client.ObjectKey{Name: defs[0].Name}, d); err != nil {
						t.Fatal(err)
					}
					d.Annotations["concurrent"] = "other"
					if err := c.Update(ctx, d); err != nil {
						t.Fatal(err)
					}
					return errors.New("conflict")
				}
				if err := c.Patch(ctx, obj, p, opts...); err != nil {
					return err
				}
				if scenario == "first lost response" && patches == 1 || scenario == "second lost response" && patches == 2 {
					return errors.New("lost response")
				}
				return nil
			}})
			err := AdoptEmptyMarkLogicCRDs(ctx, guarded, "marklogic-operator", "marklogic-operator-system", target, 100*time.Millisecond)
			wantOK := scenario == "absent" || scenario == "empty" || scenario == "kustomize"
			if (err == nil) != wantOK || patches != wantPatches {
				t.Fatalf("patches=%d want %d, adoption result: %v", patches, wantPatches, err)
			}
			if scenario == "first lost response" {
				if err := AdoptEmptyMarkLogicCRDs(ctx, guarded, "marklogic-operator", "marklogic-operator-system", target, 100*time.Millisecond); err == nil || patches != 1 {
					t.Fatal("retried adoption after an ambiguous partial write")
				}
			}
			for i, d := range defs {
				got := &apiextensionsv1.CustomResourceDefinition{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(d), got); err != nil {
					t.Fatal(err)
				}
				want := d.Annotations[releaseName]
				if wantOK || scenario == "second lost response" || i == 0 && (scenario == "first lost response" || scenario == "changed before rollback") {
					want = "marklogic-operator"
				}
				if got.UID != d.UID || got.Annotations["untouched"] != "yes" || got.Annotations["helm.sh/resource-policy"] != "keep" || got.Annotations[releaseName] != want {
					t.Fatalf("unexpected CRD identity: %s %v", got.UID, got.Annotations)
				}
			}
		})
	}
}

func renderedInstall(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	b.WriteString(renderedCRDs(t))
	for _, obj := range clusterRBAC() {
		kind := "ClusterRole"
		if _, binding := obj.(*rbacv1.ClusterRoleBinding); binding {
			kind += "Binding"
		}
		fmt.Fprintf(&b, "---\napiVersion: rbac.authorization.k8s.io/v1\nkind: %s\nmetadata:\n  name: %s\n", kind, obj.GetName())
	}
	b.WriteString("---\napiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: manager\n  namespace: marklogic-operator-system\n")
	return b.Bytes()
}

func TestEKSClusterInstallCleanup(t *testing.T) {
	ctx := context.Background()
	const namespace = "marklogic-operator-system"
	for _, scenario := range []string{"existing namespace", "existing role", "racing role", "failed second create", "lost response", "missing UID", "success", "replacement", "cleanup read failure", "changed marker"} {
		t.Run(scenario, func(t *testing.T) {
			var run EKSClusterInstall
			c := clusterClient(t)
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
			roles := clusterRBAC()
			if scenario == "existing namespace" || scenario == "existing role" {
				var existing client.Object = ns
				if scenario == "existing role" {
					existing = roles[0]
				}
				if err := c.Create(ctx, existing); err != nil {
					t.Fatal(err)
				}
				if run.Start(ctx, c, namespace) == nil {
					t.Fatal("accepted existing install")
				}
				if err := run.Cleanup(ctx, c); err != nil {
					t.Fatal(err)
				}
				if err := c.Get(ctx, client.ObjectKeyFromObject(existing), existing); err != nil {
					t.Fatal("deleted existing install")
				}
				return
			}
			if err := run.Start(ctx, c, namespace); err != nil {
				t.Fatal(err)
			}
			if scenario == "racing role" {
				if err := c.Create(ctx, roles[1]); err != nil {
					t.Fatal(err)
				}
			}
			creates := 0
			installClient := interceptor.NewClient(c, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				creates++
				if creates == 2 && scenario == "failed second create" {
					return errors.New("denied")
				}
				if err := c.Create(ctx, obj, opts...); err != nil {
					return err
				}
				if creates == 2 && (scenario == "lost response" || scenario == "missing UID") {
					if scenario == "lost response" {
						// A same-name replacement can copy the installation marker.
						if err := c.Delete(ctx, obj); err != nil {
							return err
						}
						other := obj.DeepCopyObject().(client.Object)
						other.SetUID("replacement")
						other.SetResourceVersion("")
						if err := c.Create(ctx, other); err != nil {
							return err
						}
						obj.SetUID("")
						return errors.New("response lost")
					}
					obj.SetUID("")
				}
				return nil
			}})
			remaining, err := run.prepareDeployment(ctx, installClient, renderedInstall(t))
			fail := scenario == "racing role" || scenario == "failed second create" || scenario == "lost response" || scenario == "missing UID"
			if (err != nil) != fail || fail && creates != 2 {
				t.Fatalf("unexpected create count %d, error %v", creates, err)
			}
			if !fail && (bytes.Contains(remaining, []byte("kind: ClusterRole")) || !bytes.Contains(remaining, []byte("kind: Deployment")) || len(run.rbac) != len(roles)) {
				t.Fatal("incomplete separation of RBAC and SSA resources")
			}
			if scenario == "replacement" || scenario == "changed marker" {
				obj := roles[0]
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
					t.Fatal(err)
				}
				if scenario == "replacement" {
					if err := c.Delete(ctx, obj); err != nil {
						t.Fatal(err)
					}
					obj.SetUID("replacement")
					obj.SetResourceVersion("")
					if err := c.Create(ctx, obj); err != nil {
						t.Fatal(err)
					}
				} else {
					obj.SetAnnotations(nil)
					if err := c.Update(ctx, obj); err != nil {
						t.Fatal(err)
					}
				}
			}
			cleanupClient := interceptor.NewClient(c, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if scenario == "cleanup read failure" && key.Name == roles[0].GetName() {
						return errors.New("read failed")
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					pre := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
					if pre == nil || pre.UID == nil || *pre.UID != obj.GetUID() || obj.GetUID() == "" || obj.GetUID() == "replacement" {
						t.Fatal("missing or unsafe UID precondition")
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
			keepFirst := scenario == "replacement" || scenario == "changed marker" || scenario == "cleanup read failure"
			ambiguous := scenario == "lost response" || scenario == "missing UID"
			if err := run.Cleanup(ctx, cleanupClient); (err != nil) != (keepFirst || ambiguous) {
				t.Fatalf("unexpected cleanup: %v", err)
			}
			for i, obj := range append(roles, ns) {
				err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
				keep := i == 0 && keepFirst || i == 1 && (scenario == "racing role" || ambiguous)
				if (keep && err != nil) || (!keep && !apierrors.IsNotFound(err)) {
					t.Fatalf("unexpected cleanup result %s: %v", obj.GetName(), err)
				}
			}
		})
	}
}

func TestEKSRechecksAfterRBAC(t *testing.T) {
	for _, change := range []string{"namespace", "new CRDs", "foreign CRDs", "updated CRD", "replaced RBAC"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			defs := retainedCRDs()
			c := clusterClient(t)
			if change == "updated CRD" {
				c = clusterClient(t, defs[0], defs[1])
			}
			var run EKSClusterInstall
			if err := run.Start(ctx, c, "marklogic-operator-system"); err != nil {
				t.Fatal(err)
			}
			creates := 0
			inject := interceptor.NewClient(c, interceptor.Funcs{Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if err := w.Create(ctx, obj, opts...); err != nil {
					return err
				}
				creates++
				if creates != len(clusterRBAC()) {
					return nil
				}
				switch change {
				case "namespace", "replaced RBAC":
					if change == "namespace" {
						obj = run.namespace
					}
					replacement := obj.DeepCopyObject().(client.Object)
					if err := w.Delete(ctx, replacement); err != nil {
						t.Fatal(err)
					}
					replacement.SetUID("replacement")
					replacement.SetResourceVersion("")
					if err := w.Create(ctx, replacement); err != nil {
						t.Fatal(err)
					}
				case "new CRDs", "foreign CRDs":
					for _, d := range defs {
						if change == "foreign CRDs" {
							d.Annotations[releaseName] = "foreign"
						}
						if err := w.Create(ctx, d); err != nil {
							t.Fatal(err)
						}
					}
				case "updated CRD":
					if err := w.Get(ctx, client.ObjectKeyFromObject(defs[0]), defs[0]); err != nil {
						t.Fatal(err)
					}
					defs[0].Annotations["concurrent"] = "update"
					if err := w.Update(ctx, defs[0]); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}})
			manifest, err := run.prepareDeployment(ctx, inject, renderedInstall(t))
			if creates != len(clusterRBAC()) || err == nil || len(manifest) != 0 {
				t.Fatalf("unsafe manifest after %s: creates=%d err=%v", change, creates, err)
			}
		})
	}
}

func TestEKSRefusesUnverifiedDeployment(t *testing.T) {
	for _, scenario := range []string{"partial CRDs", "unknown owner", "changed definition", "different namespace UID", "missing RBAC", "unexpected RBAC"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			c := clusterClient(t)
			var run EKSClusterInstall
			if err := run.Start(ctx, c, "marklogic-operator-system"); err != nil {
				t.Fatal(err)
			}
			manifest := renderedInstall(t)
			switch scenario {
			case "different namespace UID":
				obj := run.namespace.DeepCopy()
				if err := c.Delete(ctx, obj); err != nil {
					t.Fatal(err)
				}
				obj.UID = "new-namespace"
				obj.ResourceVersion = ""
				if err := c.Create(ctx, obj); err != nil {
					t.Fatal(err)
				}
			case "missing RBAC":
				manifest = []byte(renderedCRDs(t))
			case "unexpected RBAC":
				manifest = bytes.Replace(manifest, []byte("marklogic-operator-manager-role"), []byte("foreign"), 1)
			default:
				for i, d := range retainedCRDs() {
					if i == 1 && scenario == "partial CRDs" {
						break
					}
					if scenario == "unknown owner" {
						d.Annotations[releaseName] = "foreign"
					}
					if scenario == "changed definition" {
						d.Spec.Versions[0].Deprecated = true
					}
					if err := c.Create(ctx, d); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := run.prepareDeployment(ctx, c, manifest); err == nil || len(run.rbac) > 0 {
				t.Fatalf("unexpected deployment: %v", err)
			}
		})
	}
}

func TestFreshCRDChangeDuringInstanceCheck(t *testing.T) {
	target, err := DecodeMarkLogicCRDs(renderedCRDs(t))
	if err != nil {
		t.Fatal(err)
	}
	defs := retainedCRDs()
	c := clusterClient(t, defs[0], defs[1])
	changed := false
	reader := interceptor.NewClient(c, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if !changed {
				d := &apiextensionsv1.CustomResourceDefinition{}
				if err := c.Get(ctx, client.ObjectKey{Name: defs[0].Name}, d); err != nil {
					return err
				}
				d.Annotations["concurrent"] = "change"
				if err := c.Update(ctx, d); err != nil {
					return err
				}
				changed = true
			}
			return c.List(ctx, list, opts...)
		},
	})
	if _, err := checkFreshCRDs(t.Context(), reader, target, time.Second); !changed || err == nil || !strings.Contains(err.Error(), "changed while checking") {
		t.Fatalf("missed CRD version change while checking for instances: %v", err)
	}
}
