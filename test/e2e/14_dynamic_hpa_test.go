// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package e2e

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	ml "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

func TestDynamicHPAPVCClusterScoped(t *testing.T) {
	runDynamicHPA(t, true)
}

func TestDynamicHPAEmptyDirClusterScoped(t *testing.T) {
	runDynamicHPA(t, false)
}

func runDynamicHPA(t *testing.T, persistent bool) {
	trackTest(t)
	runTopLevelParallel(t)
	skipIfDynamicHostUnsupported(t)
	mode := "emptydir"
	if persistent {
		mode = "pvc"
	}
	var s *drainScenario
	var hpaUID types.UID
	t.Cleanup(func() {
		if s == nil {
			return
		}
		s.t = t
		if t.Failed() {
			s.diagnostics()
		}
		if hpaUID != "" {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			err := s.kube.AutoscalingV2().HorizontalPodAutoscalers(s.ns).Delete(ctx, "dynamic",
				metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &hpaUID}})
			if err != nil && !apierrors.IsNotFound(err) {
				t.Errorf("delete owned fixture HPA: %v", err)
			}
		}
		s.cleanup(t)
	})
	feature := features.New("Dynamic HPA "+mode).WithLabel("type", "dynamic-hpa").
		Setup(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			s = newDrainScenario(ctx, t, cfg, "hpa-"+mode, persistent)
			s.setup()
			s.setReplicas(1)
			s.waitIdle(1)
			s.assertGone()
			s.updateCluster(func(cluster *ml.MarklogicCluster) {
				for _, group := range cluster.Spec.MarkLogicGroups {
					if group.Name == "dynamic" {
						group.Dynamic.Autoscaling = &ml.DynamicAutoscalingConfig{Enabled: true}
					}
				}
			})
			s.eventually("parent enables child autoscaling without changing its count", func() (bool, error) {
				group := &ml.MarklogicGroup{}
				err := s.client.Resources(s.ns).Get(s.ctx, "dynamic", s.ns, group)
				return err == nil && group.Spec.Dynamic != nil && group.Spec.Dynamic.Autoscaling != nil &&
					group.Spec.Dynamic.Autoscaling.Enabled && group.Spec.Replicas != nil && *group.Spec.Replicas == 1, err
			})
			hpa, err := s.kube.AutoscalingV2().HorizontalPodAutoscalers(s.ns).Create(ctx, &autoscalingv2.HorizontalPodAutoscaler{
				ObjectMeta: metav1.ObjectMeta{Name: "dynamic", Namespace: s.ns},
				Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
					ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{
						APIVersion: ml.GroupVersion.String(), Kind: "MarklogicGroup", Name: "dynamic",
					},
					MinReplicas: ptr.To(int32(2)), MaxReplicas: 2,
					Metrics: []autoscalingv2.MetricSpec{{
						Type: autoscalingv2.ResourceMetricSourceType,
						Resource: &autoscalingv2.ResourceMetricSource{
							Name: corev1.ResourceCPU,
							Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType,
								AverageUtilization: ptr.To(int32(70))},
						},
					}},
				},
			}, metav1.CreateOptions{})
			s.must(err)
			hpaUID = hpa.UID
			s.replicaWriter = func(replicas int32) { s.setHPAReplicas(hpaUID, replicas) }
			s.setReplicas(2)
			s.waitIdle(2)
			// A real parent spec update must not reset the child's HPA-owned replicas.
			s.setTimeout(601)
			s.waitIdle(2)
			return ctx
		}).
		Assess("HPA scale changes preserve parent seed and graceful busy retirement", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			s.ctx, s.t = ctx, t
			s.busyRetirement()
			return ctx
		})
	testEnv.Test(t, feature.Feature())
}

func (s *drainScenario) setHPAReplicas(uid types.UID, replicas int32) {
	s.t.Helper()
	var generation int64
	s.must(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		hpa, err := s.kube.AutoscalingV2().HorizontalPodAutoscalers(s.ns).Get(s.ctx, "dynamic", metav1.GetOptions{})
		if err != nil {
			return err
		}
		if hpa.UID != uid {
			return errors.New("fixture HPA was replaced")
		}
		hpa.Spec.MinReplicas, hpa.Spec.MaxReplicas = ptr.To(replicas), replicas
		updated, err := s.kube.AutoscalingV2().HorizontalPodAutoscalers(s.ns).Update(s.ctx, hpa, metav1.UpdateOptions{})
		if err == nil {
			generation = updated.Generation
		}
		return err
	}))
	s.eventually("real HPA writes the group scale endpoint", func() (bool, error) {
		hpa, err := s.kube.AutoscalingV2().HorizontalPodAutoscalers(s.ns).Get(s.ctx, "dynamic", metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if hpa.UID != uid {
			return false, errors.New("fixture HPA was replaced")
		}
		if hpa.Status.ObservedGeneration == nil || *hpa.Status.ObservedGeneration < generation || hpa.Status.DesiredReplicas != replicas {
			return false, nil
		}
		group := &ml.MarklogicGroup{}
		if err := s.client.Resources(s.ns).Get(s.ctx, "dynamic", s.ns, group); err != nil {
			return false, err
		}
		if group.Spec.Replicas == nil || *group.Spec.Replicas != replicas {
			return false, nil
		}
		cluster := &ml.MarklogicCluster{}
		if err := s.client.Resources(s.ns).Get(s.ctx, "drain-cluster", s.ns, cluster); err != nil {
			return false, err
		}
		for _, entry := range cluster.Spec.MarkLogicGroups {
			if entry.Name == "dynamic" && (entry.Replicas == nil || *entry.Replicas != 1) {
				return false, errors.New("HPA changed the parent initialization seed")
			}
		}
		events, err := s.kube.CoreV1().Events(s.ns).List(s.ctx, metav1.ListOptions{
			FieldSelector: "involvedObject.uid=" + string(uid), Limit: 100,
		})
		if err != nil {
			return false, err
		}
		for _, event := range events.Items {
			if event.Reason == "SuccessfulRescale" && strings.Contains(event.Message, fmt.Sprintf("New size: %d;", replicas)) {
				return true, nil
			}
		}
		return false, nil
	})
}
