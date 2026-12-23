// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ResizeRequest keeps a worker's object names and namespace together.
type ResizeRequest struct {
	Cluster                                  client.ObjectKey
	Group, ExtraPVC, InitialSize, TargetSize string
	Timeout, DiagnosticsReserve              time.Duration
}

type ResizeOutcome struct {
	Namespace, InitialSize, RequestSize, ObservedSize, Phase string
	Passed                                                   bool
	FailReason                                               string
}

// ResizeAndWait is shared by the cluster and watched namespace suites.
// The client is safe to share. Each operation supplies its own namespace.
func ResizeAndWait(ctx context.Context, t *testing.T, c client.Client, req ResizeRequest) ResizeOutcome {
	t.Helper()
	ns := req.Cluster.Namespace
	out := ResizeOutcome{Namespace: ns, InitialSize: "unknown", RequestSize: req.TargetSize, ObservedSize: "unknown", Phase: "unknown"}
	initial, err := req.snapshot(ctx, c, req.InitialSize)
	if err != nil {
		out.FailReason = fmt.Sprintf("read initial PVC capacities: %v", err)
		return out
	}
	out.InitialSize = initial.summary
	initial.log(t, "initial")
	if !initial.matches {
		out.FailReason = fmt.Sprintf("expected both initial PVC requests and capacities to be %s", req.InitialSize)
		return out
	}

	patch := []byte(fmt.Sprintf(`{"spec":{"persistence":{"size":"%s"},"additionalVolumeClaimTemplates":[{"metadata":{"name":"%s"},"spec":{"accessModes":["ReadWriteOnce"],"resources":{"requests":{"storage":"%s"}}}}]}}`,
		req.TargetSize, req.ExtraPVC, req.TargetSize))
	cluster := &marklogicv1.MarklogicCluster{ObjectMeta: metav1.ObjectMeta{Name: req.Cluster.Name, Namespace: ns}}
	if err := c.Patch(ctx, cluster, client.RawPatch(types.MergePatchType, patch)); err != nil {
		out.FailReason = fmt.Sprintf("patch cluster: %v", err)
		return out
	}
	t.Logf("[%s] patched MarklogicCluster persistence.size + additionalVolumeClaimTemplates[%s].storage → %s", ns, req.ExtraPVC, req.TargetSize)

	deadline := time.Now().Add(req.Timeout)
	if req.DiagnosticsReserve > 0 {
		if testDeadline, ok := t.Deadline(); ok && testDeadline.Add(-req.DiagnosticsReserve).Before(deadline) {
			deadline = testDeadline.Add(-req.DiagnosticsReserve)
		}
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	groupKey := client.ObjectKey{Namespace: ns, Name: req.Group}
	var lastReadErr error
	for ctx.Err() == nil {
		// Never combine a previous Completed phase with a later PVC observation.
		out.Phase, out.ObservedSize = "unknown", "unknown"
		delay := 15 * time.Second
		group := &marklogicv1.MarklogicGroup{}
		if err := c.Get(ctx, groupKey, group); err != nil {
			lastReadErr = fmt.Errorf("get group %s: %w", groupKey, err)
			t.Logf("[%s] %v", ns, lastReadErr)
			delay = 10 * time.Second
		} else {
			if client.ObjectKeyFromObject(group) != groupKey {
				out.FailReason = fmt.Sprintf("unexpected group returned for %s", groupKey)
				return out
			}
			status := group.Status.VolumeResizeStatus
			if status != nil && status.Phase != "" {
				out.Phase = string(status.Phase)
			}
			current, err := req.snapshot(ctx, c, req.TargetSize)
			if err != nil {
				lastReadErr = fmt.Errorf("read PVC capacities: %w", err)
				t.Logf("[%s] %v", ns, lastReadErr)
			} else {
				out.ObservedSize = current.summary
				if current.uids != initial.uids {
					current.log(t, "changed")
					out.FailReason = "PVC identity changed during resize"
					return out
				}
			}
			if status != nil && status.Phase == marklogicv1.VolumeResizePhaseFailed {
				out.FailReason = fmt.Sprintf("phase=Failed reason=%s msg=%s", status.Reason, status.Message)
				return out
			}
			if status != nil && status.Phase == marklogicv1.VolumeResizePhaseCompleted && err == nil && current.matches {
				current.log(t, "completed")
				out.Passed = true
				return out
			}
			t.Logf("[%s] resize in progress: phase=%s observed=%s target=%s", ns, out.Phase, out.ObservedSize, req.TargetSize)
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
	out.FailReason = fmt.Sprintf("waiting for resize: %v (last phase=%s observed=%s)", ctx.Err(), out.Phase, out.ObservedSize)
	if lastReadErr != nil {
		out.FailReason += fmt.Sprintf(", last read error: %v", lastReadErr)
	}
	return out
}

// Each resize fixture has exactly one Pod, node-0. Fetch its two PVCs
// directly so the result cannot come from a different namespace or ordinal.
type resizeSnapshot struct {
	uids    [2]types.UID
	details [2]string
	summary string
	matches bool
}

func (s resizeSnapshot) log(t *testing.T, stage string) {
	t.Helper()
	for _, detail := range s.details {
		t.Logf("resize PVC %s %s", stage, detail)
	}
}

func (req ResizeRequest) snapshot(ctx context.Context, reader client.Reader, expected string) (resizeSnapshot, error) {
	if req.Cluster.Namespace == "" {
		return resizeSnapshot{}, fmt.Errorf("missing resize namespace")
	}
	target, err := resource.ParseQuantity(expected)
	if err != nil {
		return resizeSnapshot{}, err
	}
	s := resizeSnapshot{matches: true}
	var sizes []string
	for i, template := range []string{"datadir", req.ExtraPVC} {
		key := client.ObjectKey{Namespace: req.Cluster.Namespace, Name: template + "-" + req.Group + "-0"}
		var claim corev1.PersistentVolumeClaim
		if err := reader.Get(ctx, key, &claim); err != nil {
			return resizeSnapshot{}, fmt.Errorf("get PVC %s: %w", key, err)
		}
		if client.ObjectKeyFromObject(&claim) != key || claim.UID == "" || claim.DeletionTimestamp != nil {
			return resizeSnapshot{}, fmt.Errorf("cannot verify identity of PVC %s", key)
		}
		requested, hasRequest := claim.Spec.Resources.Requests[corev1.ResourceStorage]
		capacity, hasCapacity := claim.Status.Capacity[corev1.ResourceStorage]
		if !hasRequest || !hasCapacity {
			return resizeSnapshot{}, fmt.Errorf("missing storage request or capacity for PVC %s", key)
		}
		s.uids[i] = claim.UID
		digest := sha256.Sum256([]byte(claim.UID))
		s.details[i] = fmt.Sprintf("namespace=%s name=%s uidSHA256=%x requested=%s capacity=%s",
			claim.Namespace, claim.Name, digest[:6], requested.String(), capacity.String())
		sizes = append(sizes, template+"="+capacity.String())
		s.matches = s.matches && requested.Cmp(target) == 0 && capacity.Cmp(target) == 0
	}
	s.summary = strings.Join(sizes, " ")
	return s, nil
}
