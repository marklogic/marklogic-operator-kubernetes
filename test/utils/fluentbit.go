// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8swait "k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/yaml"
)

// WaitForFluentBit checks the same sidecar is ready on consecutive polls.
// A Running pod may still contain a crash-looping sidecar.
func WaitForFluentBit(ctx context.Context, t *testing.T, c *envconf.Config, namespace, logGroupName, logCollectorImage string) *corev1.Container {
	logConfigMapName := logGroupName + "-fluent-bit"
	t.Helper()
	resources := c.Client().Resources()
	var pod corev1.Pod
	var readyID, reason string
	err := k8swait.PollUntilContextTimeout(ctx, 3*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		previous := readyID
		readyID = ""
		pod = corev1.Pod{}
		if err := resources.Get(ctx, logGroupName+"-0", namespace, &pod); err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, err
		}
		if pod.DeletionTimestamp != nil {
			return false, nil
		}
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name != "fluent-bit" {
				continue
			}
			if status.State.Waiting != nil {
				reason = status.State.Waiting.Reason
			}
			if status.State.Terminated != nil {
				reason = status.State.Terminated.Reason
			}
			if status.Ready && status.State.Running != nil && status.ContainerID != "" {
				readyID = status.ContainerID
				return readyID == previous, nil
			}
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("Fluent Bit did not become ready in %s (last reason %q): %v", namespace, reason, err)
	}
	idx := slices.IndexFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == "fluent-bit" })
	if idx < 0 || len(pod.Spec.Containers) != 2 {
		t.Fatal("Expected MarkLogic and Fluent Bit containers")
	}
	fb := &pod.Spec.Containers[idx]
	if fb.Image != logCollectorImage {
		t.Fatalf("Expected Fluent Bit image %s", logCollectorImage)
	}
	if !slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
		return v.Name == "fluent-bit" && v.ConfigMap != nil && v.ConfigMap.Name == logConfigMapName
	}) || !slices.ContainsFunc(fb.VolumeMounts, func(m corev1.VolumeMount) bool {
		return m.Name == "fluent-bit" && m.MountPath == "/fluent-bit/etc/"
	}) {
		t.Fatalf("Fluent Bit must mount ConfigMap %s", logConfigMapName)
	}
	return fb
}

// LogPipeline contains the Fluent Bit fields checked by both E2E suites.
type LogPipeline struct {
	Inputs  []struct{ Name, Path string }
	Filters []struct {
		Name, Match, Regex string
		Add                []string
	}
	Outputs []struct{ Name, Match, Format string }
}

// ReadLogPipeline checks the output of the group-specific configuration.
func ReadLogPipeline(ctx context.Context, t *testing.T, c *envconf.Config, namespace, logConfigMapName, match string) LogPipeline {
	t.Helper()
	var cm corev1.ConfigMap
	if err := c.Client().Resources().Get(ctx, logConfigMapName, namespace, &cm); err != nil {
		t.Fatalf("Failed to read %s: %v", logConfigMapName, err)
	}
	var cfg struct{ Pipeline LogPipeline }
	if err := yaml.Unmarshal([]byte(cm.Data["fluent-bit.yaml"]), &cfg); err != nil {
		t.Fatal("Invalid Fluent Bit YAML")
	}
	outputs := cfg.Pipeline.Outputs
	if len(outputs) != 1 || outputs[0].Name != "stdout" || outputs[0].Match != match || outputs[0].Format != "json_lines" {
		t.Fatalf("Expected one stdout output matching %q in json_lines format", match)
	}
	return cfg.Pipeline
}
