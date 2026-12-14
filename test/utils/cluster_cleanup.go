// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WaitForEmptyMarkLogicCRDs accepts missing definitions and retained, empty ones.
// Never remove a CR, strip finalizers or interpret CLI diagnostics as state.
func WaitForEmptyMarkLogicCRDs(ctx context.Context, reader client.Reader, timeout time.Duration) error {
	var pending string
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		for _, resource := range []struct {
			name string
			list client.ObjectList
		}{
			{"marklogicclusters.marklogic.progress.com", &marklogicv1.MarklogicClusterList{}},
			{"marklogicgroups.marklogic.progress.com", &marklogicv1.MarklogicGroupList{}},
		} {
			pending = resource.name
			crd := &apiextensionsv1.CustomResourceDefinition{}
			if err := reader.Get(ctx, client.ObjectKey{Name: resource.name}, crd); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return false, err
			}
			if crd.DeletionTimestamp != nil {
				pending += " is terminating"
				return false, nil
			}
			if err := reader.List(ctx, resource.list, client.Limit(1)); err != nil {
				// A failed deployment can reach cleanup before API discovery
				// publishes the new resource. Never treat that as an empty list.
				if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
					pending += " API is not yet discoverable"
					return false, nil
				}
				return false, err
			}
			if meta.LenList(resource.list) > 0 {
				pending += " still has instances"
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("checking MarkLogic CRDs (%s), refusing automatic cleanup: %w", pending, err)
	}
	return nil
}

// Read the unstructured object so a newer API field cannot get lost during
// comparison with the exact chart the suite is about to install.
func liveMarkLogicCRDs(ctx context.Context, c client.Reader) (MarkLogicCRDs, error) {
	return ReadMarkLogicCRDs(func(name string) ([]byte, error) {
		d := &unstructured.Unstructured{}
		d.SetGroupVersionKind(apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition"))
		if err := c.Get(ctx, client.ObjectKey{Name: name}, d); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, err
		}
		return d.MarshalJSON()
	})
}

func checkFreshCRDs(ctx context.Context, c client.Reader, expected MarkLogicCRDs, timeout time.Duration) (MarkLogicCRDs, error) {
	defs, err := liveMarkLogicCRDs(ctx, c)
	if err != nil || len(defs) == 0 {
		return defs, err
	}
	if !defs.Matches(expected) {
		return nil, fmt.Errorf("retained CRDs do not match the fresh installation")
	}
	if err := defs.CheckOwners(); err != nil {
		return nil, err
	}
	if err := WaitForEmptyMarkLogicCRDs(ctx, c, timeout); err != nil {
		return nil, err
	}
	// Waiting for instances to disappear can take minutes. Neither a
	// no-op handoff nor the subsequent Kustomize apply has a patch that
	// would otherwise catch a replacement during that interval.
	current, err := liveMarkLogicCRDs(ctx, c)
	if err != nil {
		return nil, err
	}
	for name, d := range defs {
		if now := current[name]; now == nil || now.UID != d.UID || now.ResourceVersion != d.ResourceVersion {
			return nil, fmt.Errorf("CRD %s changed while checking instances", name)
		}
	}
	return defs, nil
}

// AdoptEmptyMarkLogicCRDs hands a known, empty pair to the fresh Helm suite.
// A clean cluster needs no handoff. A previous chart with a different schema
// must be upgraded explicitly before a fresh install.
func AdoptEmptyMarkLogicCRDs(ctx context.Context, c client.Client, release, namespace string, expected MarkLogicCRDs, timeout time.Duration) error {
	read := func() (MarkLogicCRDs, error) { return liveMarkLogicCRDs(ctx, c) }
	defs, err := checkFreshCRDs(ctx, c, expected, timeout)
	if err != nil || len(defs) == 0 {
		return err
	}
	owner := types.NamespacedName{Name: release, Namespace: namespace}
	err = defs.Adopt(owner, func(name string, patch []byte) (string, error) {
		d := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if err := c.Patch(ctx, d, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return "", err
		}
		return d.ResourceVersion, nil
	}, read)
	if err != nil {
		return err
	}
	live, err := checkFreshCRDs(ctx, c, expected, timeout)
	if err != nil {
		return err
	}
	if len(live) == 0 {
		return fmt.Errorf("CRDs disappeared during adoption")
	}
	for name, d := range live {
		if d.UID != defs[name].UID || d.Owner() != owner || d.Labels[managedBy] != "Helm" {
			return fmt.Errorf("CRD %s identity changed during adoption", name)
		}
	}
	return nil
}

// EKSClusterInstall tracks the namespace created by this fresh Kustomize run
// and the cluster-scoped RBAC in config/default. Helm retains empty CRDs across
// suites, so deleting the entire Kustomize manifest is unsafe on persistent EKS.
type EKSClusterInstall struct {
	namespace    *corev1.Namespace
	rbac         []client.Object
	applyStarted bool
}

func clusterRBAC() []client.Object {
	var resources []client.Object
	for _, suffix := range []string{"manager-rolebinding", "metrics-auth-rolebinding"} {
		resources = append(resources, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "marklogic-operator-" + suffix}})
	}
	for _, suffix := range []string{"manager-role", "metrics-auth-role", "metrics-reader"} {
		resources = append(resources, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "marklogic-operator-" + suffix}})
	}
	return resources
}

func (run *EKSClusterInstall) Start(ctx context.Context, c client.Client, namespace string) error {
	if namespace != "marklogic-operator-system" {
		return fmt.Errorf("unexpected Kustomize operator namespace %q", namespace)
	}
	for _, resource := range clusterRBAC() {
		if err := c.Get(ctx, client.ObjectKeyFromObject(resource), resource); !apierrors.IsNotFound(err) {
			if err != nil {
				return err
			}
			return fmt.Errorf("refusing to adopt existing %T %s", resource, resource.GetName())
		}
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	if err := c.Create(ctx, ns); err != nil {
		return err
	}
	run.namespace = ns
	return nil
}

const installUID = "e2e.marklogic.progress.com/install-uid"

// Deploy renders once, after the existing server dry-run. Create the five
// shared RBAC objects exclusively so a concurrent install cannot be adopted.
// Keep the normal kubectl field manager for the rest of the manifest.
func (run *EKSClusterInstall) Deploy(ctx context.Context, c client.Client) error {
	// A make prerequisite may print diagnostics on stdout. Keep them out of YAML.
	file, err := os.CreateTemp("", "marklogic-eks-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	cmd := exec.CommandContext(ctx, "make", "deploy", "E2E_RUNTIME=eks", "EKS_RENDER_ONLY=true")
	cmd.Env = append(os.Environ(), "EKS_RENDER_FILE="+file.Name())
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("rendering EKS deployment: %w", err)
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	manifest, err := run.prepareDeployment(ctx, c, raw)
	if err != nil {
		return err
	}
	run.applyStarted = true
	kubectl := os.Getenv("KUBECTL")
	if kubectl == "" {
		kubectl = "kubectl"
	}
	cmd = exec.CommandContext(ctx, kubectl, "apply", "--server-side", "-f", "-")
	cmd.Stdin = bytes.NewReader(manifest)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// Preserve the original YAML for kubectl. Reject unexpected or missing
// cluster-scoped resources before the first RBAC create.
func splitDeployment(raw []byte, namespace string) ([]byte, []client.Object, MarkLogicCRDs, error) {
	expected := map[string]client.Object{}
	for _, obj := range clusterRBAC() {
		expected[obj.GetName()] = obj
	}
	reader := yaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(raw)))
	var manifest, crds bytes.Buffer
	var resources []client.Object
	for {
		doc, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, nil, err
		}
		doc = bytes.TrimPrefix(doc, []byte("---\n"))
		var meta metav1.PartialObjectMetadata
		if err := yaml.Unmarshal(doc, &meta); err != nil {
			return nil, nil, nil, err
		}
		switch meta.Kind {
		case "ClusterRole", "ClusterRoleBinding":
			obj := expected[meta.Name]
			if obj == nil || meta.APIVersion != rbacv1.SchemeGroupVersion.String() || meta.Namespace != "" {
				return nil, nil, nil, fmt.Errorf("unexpected cluster RBAC %s", meta.Name)
			}
			_, role := obj.(*rbacv1.ClusterRole)
			if role != (meta.Kind == "ClusterRole") {
				return nil, nil, nil, fmt.Errorf("unexpected kind for %s", meta.Name)
			}
			if err := yaml.Unmarshal(doc, obj); err != nil {
				return nil, nil, nil, err
			}
			resources = append(resources, obj)
			delete(expected, meta.Name)
			continue
		case "CustomResourceDefinition":
			crds.WriteString("---\n")
			crds.Write(doc)
		case "Namespace":
			if meta.Name != namespace {
				return nil, nil, nil, fmt.Errorf("unexpected EKS namespace %s", meta.Name)
			}
		default:
			if meta.Namespace != namespace {
				return nil, nil, nil, fmt.Errorf("unexpected EKS deployment object %s/%s", meta.Kind, meta.Name)
			}
		}
		manifest.WriteString("---\n")
		manifest.Write(doc)
	}
	if len(expected) != 0 {
		return nil, nil, nil, fmt.Errorf("missing cluster RBAC in EKS deployment")
	}
	target, err := DecodeMarkLogicCRDs(crds.String())
	if err != nil {
		return nil, nil, nil, err
	}
	return manifest.Bytes(), resources, target, nil
}

func (run *EKSClusterInstall) prepareDeployment(ctx context.Context, c client.Client, raw []byte) ([]byte, error) {
	if run.namespace == nil || run.namespace.UID == "" {
		return nil, fmt.Errorf("missing EKS installation namespace UID")
	}
	manifest, resources, target, err := splitDeployment(raw, run.namespace.Name)
	if err != nil {
		return nil, err
	}
	initial, err := checkFreshCRDs(ctx, c, target, 3*time.Minute)
	if err != nil {
		return nil, err
	}
	if err := CheckEKSNamespace(ctx, c, run.namespace); err != nil {
		return nil, err
	}
	for _, obj := range resources {
		annotations := obj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[installUID] = string(run.namespace.UID)
		obj.SetAnnotations(annotations)
		err := c.Create(ctx, obj)
		if apierrors.IsAlreadyExists(err) {
			return nil, err
		}
		// Keep ambiguous creates for diagnostics, never for deletion. A
		// replacement can copy the marker but cannot inherit the original UID.
		run.rbac = append(run.rbac, obj)
		if err != nil {
			obj.SetUID("")
			return nil, fmt.Errorf("creating RBAC %s: %w", obj.GetName(), err)
		}
		if obj.GetUID() == "" || obj.GetResourceVersion() == "" || obj.GetAnnotations()[installUID] != string(run.namespace.UID) {
			obj.SetUID("")
			return nil, fmt.Errorf("unverified RBAC resource %s", obj.GetName())
		}
	}
	// Creation can take multiple API round trips. Recheck the original
	// identities before handing any YAML to the name-based apply command.
	current, err := checkFreshCRDs(ctx, c, target, 3*time.Minute)
	if err != nil {
		return nil, err
	}
	if len(initial) != len(current) {
		return nil, fmt.Errorf("CRD set changed while creating EKS RBAC")
	}
	for name, d := range initial {
		if now := current[name]; now == nil || now.UID != d.UID || now.ResourceVersion != d.ResourceVersion {
			return nil, fmt.Errorf("CRD %s changed while creating EKS RBAC", name)
		}
	}
	for _, obj := range run.rbac {
		live, err := run.verifiedRBAC(ctx, c, obj)
		if err != nil {
			return nil, err
		}
		if live.GetResourceVersion() != obj.GetResourceVersion() || live.GetDeletionTimestamp() != nil {
			return nil, fmt.Errorf("RBAC %s changed before deployment", obj.GetName())
		}
	}
	if err := CheckEKSNamespace(ctx, c, run.namespace); err != nil {
		return nil, err
	}
	return manifest, nil
}

func (run *EKSClusterInstall) verifiedRBAC(ctx context.Context, c client.Reader, obj client.Object) (client.Object, error) {
	live := obj.DeepCopyObject().(client.Object)
	live.SetAnnotations(nil)
	live.SetUID("")
	live.SetResourceVersion("")
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
		return nil, err
	}
	if obj.GetUID() == "" || live.GetUID() != obj.GetUID() || live.GetResourceVersion() == "" ||
		live.GetAnnotations()[installUID] != string(run.namespace.UID) {
		return nil, fmt.Errorf("keeping unverified RBAC %s", obj.GetName())
	}
	return live, nil
}

// CheckEKSNamespace guards commands that accept a namespace name but no UID.
func CheckEKSNamespace(ctx context.Context, c client.Reader, ns *corev1.Namespace) error {
	if ns == nil || ns.UID == "" {
		return fmt.Errorf("missing EKS installation namespace UID")
	}
	current := &corev1.Namespace{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(ns), current); err != nil {
		return err
	}
	if current.UID != ns.UID || current.DeletionTimestamp != nil {
		return fmt.Errorf("namespace %s changed during EKS setup", ns.Name)
	}
	return nil
}

// DeleteEKSNamespace only removes the namespace returned by the create call.
func DeleteEKSNamespace(ctx context.Context, c client.Client, ns *corev1.Namespace) error {
	if ns == nil || ns.UID == "" {
		return fmt.Errorf("refusing to delete namespace without a UID")
	}
	return deleteFixture(ctx, c, ns)
}

func (run *EKSClusterInstall) Cleanup(ctx context.Context, c client.Client) error {
	if run.namespace == nil {
		return nil
	}
	// Only the actual apply can have started a manager. A preflight
	// rejection must not depend on another installation's CRs disappearing.
	if run.applyStarted {
		if err := WaitForEmptyMarkLogicCRDs(ctx, c, 3*time.Minute); err != nil {
			return err
		}
	}
	var errs []error
	for i := len(run.rbac) - 1; i >= 0; i-- {
		live, err := run.verifiedRBAC(ctx, c, run.rbac[i])
		if err != nil {
			if !apierrors.IsNotFound(err) {
				errs = append(errs, err)
			}
			continue
		}
		uid, rv := live.GetUID(), live.GetResourceVersion()
		errs = append(errs, client.IgnoreNotFound(c.Delete(ctx, live, client.Preconditions{UID: &uid, ResourceVersion: &rv})))
	}
	return errors.Join(append(errs, DeleteEKSNamespace(ctx, c, run.namespace))...)
}
