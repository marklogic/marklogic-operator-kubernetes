// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const legacyFluentBit = "fluent-bit"

// DisabledLogCollection records the shared ConfigMap before creating a cluster
// with log collection disabled. Older releases may have left it in place.
type DisabledLogCollection struct {
	namespace, groupConfigMap string
	legacyUID                 types.UID
	legacyVersion             string
}

func CaptureDisabledLogCollection(ctx context.Context, reader client.Reader, namespace, groupConfigMap string) (DisabledLogCollection, error) {
	before := DisabledLogCollection{namespace: namespace, groupConfigMap: groupConfigMap}
	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: namespace, Name: legacyFluentBit}
	if err := reader.Get(ctx, key, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return before, nil
		}
		return before, fmt.Errorf("read legacy ConfigMap %s: %w", key, err)
	}
	if cm.UID == "" || cm.ResourceVersion == "" {
		return before, fmt.Errorf("cannot verify legacy ConfigMap %s without UID and resource version", key)
	}
	before.legacyUID, before.legacyVersion = cm.UID, cm.ResourceVersion
	return before, nil
}

func (before DisabledLogCollection) CheckConfigMaps(ctx context.Context, reader client.Reader) error {
	key := client.ObjectKey{Namespace: before.namespace, Name: before.groupConfigMap}
	if err := reader.Get(ctx, key, &corev1.ConfigMap{}); err == nil {
		return fmt.Errorf("unexpected ConfigMap %s with log collection disabled", key)
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("read group ConfigMap %s: %w", key, err)
	}
	after, err := CaptureDisabledLogCollection(ctx, reader, before.namespace, before.groupConfigMap)
	if err != nil {
		return err
	}
	if before != after {
		return fmt.Errorf("legacy ConfigMap %s/%s changed with log collection disabled", before.namespace, legacyFluentBit)
	}
	return nil
}

func (before DisabledLogCollection) CheckPod(pod *corev1.Pod) error {
	if len(pod.Spec.Containers) != 1 || pod.Spec.Containers[0].Name != "marklogic-server" {
		return fmt.Errorf("expected only the marklogic-server container in Pod %s", pod.Name)
	}
	isLogConfig := func(name string) bool { return name == legacyFluentBit || name == before.groupConfigMap }
	for _, volume := range pod.Spec.Volumes {
		if isLogConfig(volume.Name) || (volume.ConfigMap != nil && isLogConfig(volume.ConfigMap.Name)) {
			return fmt.Errorf("unexpected fluent-bit volume %s in Pod %s", volume.Name, pod.Name)
		}
		if volume.Projected != nil {
			for _, source := range volume.Projected.Sources {
				if source.ConfigMap != nil && isLogConfig(source.ConfigMap.Name) {
					return fmt.Errorf("unexpected fluent-bit projection in volume %s of Pod %s", volume.Name, pod.Name)
				}
			}
		}
	}
	for _, containers := range [][]corev1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
		for _, container := range containers {
			if container.Name == legacyFluentBit {
				return fmt.Errorf("unexpected fluent-bit sidecar in Pod %s", pod.Name)
			}
			for _, mount := range container.VolumeMounts {
				if isLogConfig(mount.Name) || strings.HasPrefix(mount.MountPath+"/", "/fluent-bit/") {
					return fmt.Errorf("unexpected fluent-bit mount %s in container %s", mount.Name, container.Name)
				}
			}
		}
	}
	return nil
}
