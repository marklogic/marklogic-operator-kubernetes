// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Each namespace has its own state. Both workers use the same client.
type resizeFixture struct {
	client.Client
	states map[string]*resizeState
}

type resizeState struct {
	patched bool
	round   int
	observe func(int, client.Object) error
}

func (f resizeFixture) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	s := f.states[key.Namespace]
	if s == nil {
		return fmt.Errorf("unexpected namespace %q", key.Namespace)
	}
	obj.SetNamespace(key.Namespace)
	obj.SetName(key.Name)
	obj.SetUID(types.UID(key.String()))
	switch v := obj.(type) {
	case *marklogicv1.MarklogicGroup:
		if key.Name != "node" || !s.patched {
			return fmt.Errorf("unexpected group lookup %s", key)
		}
		s.round++
		v.Status.VolumeResizeStatus = &marklogicv1.VolumeResizeStatus{Phase: marklogicv1.VolumeResizePhaseCompleted}
	case *corev1.PersistentVolumeClaim:
		if key.Name != "datadir-node-0" && key.Name != "logs-node-0" {
			return fmt.Errorf("unexpected PVC lookup %s", key)
		}
		size := "2Gi"
		if s.patched {
			size = "3072Mi"
		}
		v.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)}
		v.Status.Capacity = v.Spec.Resources.Requests.DeepCopy()
	default:
		return fmt.Errorf("unexpected lookup %T", obj)
	}
	if s.observe != nil {
		return s.observe(s.round, obj)
	}
	return nil
}

func (f resizeFixture) Patch(_ context.Context, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
	s := f.states[obj.GetNamespace()]
	data, err := patch.Data(obj)
	if s == nil || s.patched || obj.GetName() != "cluster" || err != nil ||
		patch.Type() != types.MergePatchType || strings.Count(string(data), "3Gi") != 2 || !strings.Contains(string(data), `"logs"`) {
		return fmt.Errorf("unexpected resize patch for %s", client.ObjectKeyFromObject(obj))
	}
	s.patched = true
	return nil
}

func resizeRequest(ns string) ResizeRequest {
	return ResizeRequest{Cluster: client.ObjectKey{Namespace: ns, Name: "cluster"}, Group: "node", ExtraPVC: "logs",
		InitialSize: "2Gi", TargetSize: "3Gi", Timeout: 16 * time.Second}
}

func TestResizeInterleavedNamespaces(t *testing.T) {
	for _, stalled := range []string{"datadir-node-0", "logs-node-0"} {
		t.Run(stalled, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Stop A partway through validation until B has finished. A
				// serial implementation cannot make progress through this barrier.
				waiting, finished := make(chan struct{}), make(chan struct{})
				c := resizeFixture{states: map[string]*resizeState{"a": {}, "b": {}}}
				c.states["a"].observe = func(round int, obj client.Object) error {
					if round > 0 && obj.GetName() == stalled {
						if round == 1 {
							close(waiting)
							<-finished
						}
						obj.(*corev1.PersistentVolumeClaim).Status.Capacity[corev1.ResourceStorage] = resource.MustParse("2Gi")
					}
					return nil
				}
				results := make(chan ResizeOutcome, 1)
				go func() { results <- ResizeAndWait(t.Context(), t, c, resizeRequest("a")) }()
				<-waiting
				b := ResizeAndWait(t.Context(), t, c, resizeRequest("b"))
				close(finished)
				a := <-results
				if a.Passed || a.Namespace != "a" || !strings.Contains(a.ObservedSize, strings.TrimSuffix(stalled, "-node-0")+"=2Gi") ||
					!b.Passed || b.Namespace != "b" || b.InitialSize != "datadir=2Gi logs=2Gi" || b.ObservedSize != "datadir=3Gi logs=3Gi" {
					t.Fatalf("mixed outcomes: A=%+v B=%+v", a, b)
				}
			})
		})
	}
}

func TestResizeRequiresCurrentEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, reason  string
		noPatch, pass bool
	}{
		{"initial denied", "initial forbidden", true, false},
		{"initial target", "expected both initial", true, false},
		{"initial request changed", "expected both initial", true, false},
		{"missing UID", "identity", true, false},
		{"changed UID", "identity changed", false, false},
		{"foreign namespace", "identity", false, false},
		{"wrong ordinal", "identity", false, false},
		{"deleting", "identity", false, false},
		{"missing capacity", "missing storage", false, false},
		{"unchanged request", "deadline", false, false},
		{"oversized capacity", "deadline", false, false},
		{"read denied", "PVC forbidden", false, false},
		{"transient read error", "", false, true},
		{"group denied", "group forbidden", false, false},
		{"failed phase", "phase=Failed", false, false},
		{"stale phase", "phase=unknown", false, false},
		{"eventual completion", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				state := &resizeState{}
				state.observe = func(round int, obj client.Object) error {
					if g, ok := obj.(*marklogicv1.MarklogicGroup); ok {
						switch tc.name {
						case "group denied":
							return errors.New("group forbidden")
						case "failed phase":
							g.Status.VolumeResizeStatus.Phase = marklogicv1.VolumeResizePhaseFailed
						case "stale phase":
							if round > 1 {
								g.Status.VolumeResizeStatus = nil
							}
						}
						return nil
					}
					claim := obj.(*corev1.PersistentVolumeClaim)
					if claim.Name != "logs-node-0" {
						return nil
					}
					if round == 0 {
						switch tc.name {
						case "initial denied":
							return errors.New("initial forbidden")
						case "initial target":
							claim.Status.Capacity[corev1.ResourceStorage] = resource.MustParse("3Gi")
						case "initial request changed":
							claim.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("3Gi")
						case "missing UID":
							claim.UID = ""
						}
						return nil
					}
					switch tc.name {
					case "changed UID":
						claim.UID = "replacement"
					case "foreign namespace":
						claim.Namespace = "other"
					case "wrong ordinal":
						claim.Name = "logs-node-1"
					case "deleting":
						now := metav1.Now()
						claim.DeletionTimestamp = &now
					case "missing capacity":
						claim.Status.Capacity = nil
					case "unchanged request":
						claim.Spec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("2Gi")
					case "oversized capacity":
						claim.Status.Capacity[corev1.ResourceStorage] = resource.MustParse("4Gi")
					case "read denied":
						return errors.New("PVC forbidden")
					case "transient read error":
						if round == 1 {
							return errors.New("temporary error")
						}
					case "stale phase", "eventual completion":
						if round == 1 {
							claim.Status.Capacity[corev1.ResourceStorage] = resource.MustParse("2Gi")
						}
					}
					return nil
				}
				c := resizeFixture{states: map[string]*resizeState{"a": state}}
				out := ResizeAndWait(t.Context(), t, c, resizeRequest("a"))
				if out.Passed != tc.pass || state.patched == tc.noPatch || !strings.Contains(out.FailReason, tc.reason) {
					t.Fatalf("unexpected evidence %+v, patched=%t", out, state.patched)
				}
				if tc.name == "initial denied" && out.InitialSize != "unknown" {
					t.Fatalf("invented initial capacity %s", out.InitialSize)
				}
				if tc.pass && state.round != 2 {
					t.Fatalf("expected success on the second observation, got round %d", state.round)
				}
			})
		})
	}
}
