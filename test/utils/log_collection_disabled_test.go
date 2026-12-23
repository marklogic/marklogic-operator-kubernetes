// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestDisabledLogCollectionConfigMaps(t *testing.T) {
	const ns, group = "ml-ns-log", "lognode-fluent-bit"
	cm := func(name string, uid types.UID, version string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: uid, ResourceVersion: version}}
	}
	ctx := t.Context()
	empty := watchedClient(t)
	legacy := watchedClient(t, cm("fluent-bit", "old", "10"))
	for _, tc := range []struct {
		name          string
		before, after client.Reader
		wantErr       bool
	}{
		{"still absent", empty, empty, false},
		{"preserved upgrade configuration", legacy, legacy, false},
		{"created legacy configuration", empty, legacy, true},
		{"deleted legacy configuration", legacy, empty, true},
		{"changed legacy configuration", legacy, watchedClient(t, cm("fluent-bit", "old", "11")), true},
		{"replaced legacy configuration", legacy, watchedClient(t, cm("fluent-bit", "new", "10")), true},
		{"created group configuration", empty, watchedClient(t, cm(group, "new", "1")), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, err := CaptureDisabledLogCollection(ctx, tc.before, ns, group)
			if err != nil {
				t.Fatal(err)
			}
			if err := before.CheckConfigMaps(ctx, tc.after); (err != nil) != tc.wantErr {
				t.Fatalf("check returned %v, want error %v", err, tc.wantErr)
			}
		})
	}
	if _, err := CaptureDisabledLogCollection(ctx, watchedClient(t, cm("fluent-bit", "", "10")), ns, group); err == nil {
		t.Fatal("cannot identify a legacy ConfigMap without a UID")
	}
	for _, name := range []string{"fluent-bit", group} {
		t.Run("read failure "+name, func(t *testing.T) {
			denied := errors.New("access denied")
			reader := interceptor.NewClient(empty, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == name {
						return denied
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			if name == "fluent-bit" {
				if _, err := CaptureDisabledLogCollection(ctx, reader, ns, group); !errors.Is(err, denied) {
					t.Fatalf("lost initial read failure: %v", err)
				}
			}
			before, err := CaptureDisabledLogCollection(ctx, empty, ns, group)
			if err != nil {
				t.Fatal(err)
			}
			if err := before.CheckConfigMaps(ctx, reader); !errors.Is(err, denied) {
				t.Fatalf("lost final read failure: %v", err)
			}
		})
	}
}

func TestDisabledLogCollectionPod(t *testing.T) {
	const group = "lognode-fluent-bit"
	before := DisabledLogCollection{groupConfigMap: group}
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		Containers:     []corev1.Container{{Name: "marklogic-server"}},
		InitContainers: []corev1.Container{{Name: "init"}},
		Volumes: []corev1.Volume{{Name: "config", VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "scripts"}},
		}}},
	}}
	if err := before.CheckPod(pod); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*corev1.PodSpec)
	}{
		{"no server", func(p *corev1.PodSpec) { p.Containers = nil }},
		{"wrong server", func(p *corev1.PodSpec) { p.Containers[0].Name = "other" }},
		{"sidecar", func(p *corev1.PodSpec) { p.Containers = append(p.Containers, corev1.Container{Name: "fluent-bit"}) }},
		{"init sidecar", func(p *corev1.PodSpec) { p.InitContainers[0].Name = "fluent-bit" }},
		{"volume", func(p *corev1.PodSpec) { p.Volumes[0].Name = "fluent-bit" }},
		{"legacy volume source", func(p *corev1.PodSpec) { p.Volumes[0].ConfigMap.Name = "fluent-bit" }},
		{"group volume source", func(p *corev1.PodSpec) { p.Volumes[0].ConfigMap.Name = group }},
		{"projected legacy source", func(p *corev1.PodSpec) {
			source := corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "fluent-bit"}}
			p.Volumes[0].VolumeSource = corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{{ConfigMap: &source}},
			}}
		}},
		{"legacy mount", func(p *corev1.PodSpec) {
			p.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "fluent-bit", MountPath: "/etc/config"}}
		}},
		{"init mount path", func(p *corev1.PodSpec) {
			p.InitContainers[0].VolumeMounts = []corev1.VolumeMount{{Name: "config", MountPath: "/fluent-bit/etc/"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := pod.DeepCopy()
			tc.change(&changed.Spec)
			if err := before.CheckPod(changed); err == nil {
				t.Fatal("unexpected Pod configuration accepted")
			}
		})
	}
}
