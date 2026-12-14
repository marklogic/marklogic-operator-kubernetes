// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"fmt"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WaitForEmptyMarkLogicCRDs accepts missing definitions and retained, empty ones.
// Never remove a CR, strip finalizers or interpret CLI diagnostics as state.
func WaitForEmptyMarkLogicCRDs(ctx context.Context, reader client.Reader, timeout time.Duration) error {
	_, err := emptyMarkLogicCRDs(ctx, reader, timeout)
	return err
}

func emptyMarkLogicCRDs(ctx context.Context, reader client.Reader, timeout time.Duration) ([]*apiextensionsv1.CustomResourceDefinition, error) {
	var empty []*apiextensionsv1.CustomResourceDefinition
	var pending string
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		empty = empty[:0]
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
				return false, err
			}
			if meta.LenList(resource.list) > 0 {
				pending += " still has instances"
				return false, nil
			}
			empty = append(empty, crd)
		}
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("checking MarkLogic CRDs (%s), refusing automatic cleanup: %w", pending, err)
	}
	return empty, nil
}

// AdoptEmptyMarkLogicCRDs is only for a fresh Helm suite on the dedicated
// test cluster. Check both definitions before changing either of them.
func AdoptEmptyMarkLogicCRDs(ctx context.Context, c client.Client, release, namespace string, timeout time.Duration) error {
	definitions, err := emptyMarkLogicCRDs(ctx, c, timeout)
	if err != nil {
		return err
	}
	for _, crd := range definitions {
		original := crd.DeepCopy()
		if crd.Labels == nil {
			crd.Labels = map[string]string{}
		}
		if crd.Annotations == nil {
			crd.Annotations = map[string]string{}
		}
		crd.Labels["app.kubernetes.io/managed-by"] = "Helm"
		crd.Annotations["meta.helm.sh/release-name"] = release
		crd.Annotations["meta.helm.sh/release-namespace"] = namespace
		if err := c.Patch(ctx, crd, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return fmt.Errorf("adopting empty CRD %s: %w", crd.Name, err)
		}
	}
	return nil
}

// EKSClusterInstall tracks the namespace created by this fresh Kustomize run
// and the cluster-scoped RBAC in config/default. Helm retains empty CRDs across
// suites, so deleting the entire Kustomize manifest is unsafe on persistent EKS.
type EKSClusterInstall struct {
	namespace *corev1.Namespace
	rbac      []client.Object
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

// Record the installed objects once. A later same-name replacement must survive cleanup.
func (run *EKSClusterInstall) RecordRBAC(ctx context.Context, c client.Reader) error {
	resources := clusterRBAC()
	for _, obj := range resources {
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			return err
		}
		if obj.GetUID() == "" || obj.GetDeletionTimestamp() != nil {
			return fmt.Errorf("unverified RBAC resource %s", obj.GetName())
		}
	}
	run.rbac = resources
	return nil
}

func (run *EKSClusterInstall) Cleanup(ctx context.Context, c client.Client) error {
	if run.namespace == nil {
		return nil
	}
	for _, obj := range append(run.rbac, run.namespace) {
		if obj.GetUID() == "" {
			return fmt.Errorf("refusing to delete %s without a UID", obj.GetName())
		}
		if err := deleteFixture(ctx, c, obj); err != nil {
			return err
		}
	}
	return nil
}
