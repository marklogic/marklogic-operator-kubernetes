// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"fmt"
	"slices"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CleanupWatchedWorkload keeps the Helm-managed namespace and RBAC in place.
// Delete only known test clusters, then let the operator and Kubernetes collect
// their workloads before the next test reuses the same names.
func CleanupWatchedWorkload(ctx context.Context, c client.Client, namespace string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var allowed []string
	switch namespace {
	case "ml-ns-haproxy", "ml-ns-haproxy-path":
		allowed = []string{"marklogicclusters"}
	case "ml-ns-log":
		allowed = []string{"ml-no-logs", "ml-partial-logs", "ml-custom-resources", "ml-custom-filters"}
	default:
		return fmt.Errorf("refusing workload cleanup in namespace %q", namespace)
	}
	var clusters marklogicv1.MarklogicClusterList
	if err := c.List(ctx, &clusters, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("list MarklogicClusters in %s: %w", namespace, err)
	}
	for _, cluster := range clusters.Items {
		if !slices.Contains(allowed, cluster.Name) {
			return fmt.Errorf("unexpected MarklogicCluster %s/%s", namespace, cluster.Name)
		}
	}
	for i := range clusters.Items {
		if err := deleteFixture(ctx, c, &clusters.Items[i]); err != nil {
			return err
		}
	}

	var pending, claimUID string
	err := wait.PollUntilContextCancel(ctx, 3*time.Second, true, func(ctx context.Context) (bool, error) {
		for _, list := range []client.ObjectList{
			&marklogicv1.MarklogicClusterList{}, &marklogicv1.MarklogicGroupList{},
			&appsv1.StatefulSetList{}, &appsv1.DeploymentList{}, &corev1.PodList{}, &corev1.ServiceList{},
		} {
			if err := c.List(ctx, list, client.InNamespace(namespace)); err != nil {
				return false, fmt.Errorf("list %T in %s: %w", list, namespace, err)
			}
			items, err := meta.ExtractList(list)
			if err != nil {
				return false, err
			}
			if len(items) > 0 {
				obj, err := meta.Accessor(items[0])
				if err != nil {
					return false, err
				}
				pending = fmt.Sprintf("%T %s/%s", items[0], namespace, obj.GetName())
				return false, nil
			}
		}
		// HAProxy fixtures use a single retained claim. Never delete the log
		// suite's shared claim or issue a namespace-wide PVC deletion.
		if namespace != "ml-ns-log" {
			var claim corev1.PersistentVolumeClaim
			key := client.ObjectKey{Namespace: namespace, Name: "datadir-ml-0"}
			if err := c.Get(ctx, key, &claim); apierrors.IsNotFound(err) {
				return true, nil
			} else if err != nil {
				return false, fmt.Errorf("get PVC %s: %w", key, err)
			}
			if claim.Labels["app.kubernetes.io/instance"] != "ml" ||
				claim.Labels["app.kubernetes.io/managed-by"] != "marklogic-operator" {
				return false, fmt.Errorf("refusing to delete unrelated PVC %s", key)
			}
			if claimUID != "" {
				if claimUID != string(claim.UID) {
					return false, fmt.Errorf("PVC %s was replaced during cleanup", key)
				}
				return false, nil
			}
			claimUID = string(claim.UID)
			pending = "PVC " + key.String()
			return false, deleteFixture(ctx, c, &claim)
		}
		return true, nil
	})
	if err != nil && pending != "" {
		return fmt.Errorf("cleanup in %s (last pending: %s): %w", namespace, pending, err)
	}
	return err
}

func deleteFixture(ctx context.Context, c client.Client, obj client.Object) error {
	if obj.GetDeletionTimestamp() != nil {
		return nil
	}
	uid := obj.GetUID()
	if err := client.IgnoreNotFound(c.Delete(ctx, obj, client.Preconditions{UID: &uid})); err != nil {
		return fmt.Errorf("delete %T %s: %w", obj, client.ObjectKeyFromObject(obj), err)
	}
	return nil
}
