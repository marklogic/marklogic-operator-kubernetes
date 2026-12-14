// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"encoding/json"
	"maps"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Track keys rather than annotation values or whole network policies. External
// controllers can add metadata and admission may select an IngressClass.
const networkFieldsAnnotation = "marklogic.progress.com/network-fields"

type networkFields struct {
	Labels       []string `json:"labels,omitempty"`
	Annotations  []string `json:"annotations,omitempty"`
	IngressClass string   `json:"ingressClass,omitempty"`
}

func syncNetworkMetadata(live, desired *metav1.ObjectMeta, class string) (changed bool, previousClass string, err error) {
	var previous networkFields
	if raw := live.Annotations[networkFieldsAnnotation]; raw != "" && live != desired {
		// Unknown or legacy ownership permits additions, never pruning.
		if json.Unmarshal([]byte(raw), &previous) != nil {
			previous = networkFields{}
		}
	}
	annotations := maps.Clone(desired.Annotations)
	delete(annotations, networkFieldsAnnotation)
	fields, err := json.Marshal(networkFields{
		Labels:       slices.Sorted(maps.Keys(desired.Labels)),
		Annotations:  slices.Sorted(maps.Keys(annotations)),
		IngressClass: class,
	})
	if err != nil {
		return false, "", err
	}
	merge := func(existing, wanted map[string]string, managed []string) map[string]string {
		out := make(map[string]string, len(existing)+len(wanted))
		maps.Copy(out, existing)
		for _, key := range managed {
			delete(out, key)
		}
		maps.Copy(out, wanted)
		return out
	}
	labels := merge(live.Labels, desired.Labels, previous.Labels)
	annotations = merge(live.Annotations, annotations, previous.Annotations)
	annotations[networkFieldsAnnotation] = string(fields)
	changed = !maps.Equal(live.Labels, labels) || !maps.Equal(live.Annotations, annotations)
	live.Labels, live.Annotations = labels, annotations
	return changed, previous.IngressClass, nil
}
