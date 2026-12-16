// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package k8sutil

import (
	"context"
	"strings"
	"testing"

	marklogicv1 "github.com/marklogic/marklogic-operator-kubernetes/api/v1"
	"github.com/marklogic/marklogic-operator-kubernetes/pkg/result"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
)

func configGroup(c client.Client, name string) *OperatorContext {
	group := &marklogicv1.MarklogicGroup{
		TypeMeta:   metav1.TypeMeta{Kind: "MarklogicGroup", APIVersion: marklogicv1.GroupVersion.String()},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", UID: types.UID(name + "-uid")},
		Spec:       marklogicv1.MarklogicGroupSpec{Name: name, LogCollection: &marklogicv1.LogCollection{Enabled: true, Files: marklogicv1.LogFilesConfig{ErrorLogs: true}}},
	}
	group.Spec.Service.Type = corev1.ServiceTypeClusterIP
	return &OperatorContext{Ctx: context.Background(), Client: c, MarklogicGroup: group}
}

func requireGroupStep(t *testing.T, step result.ReconcileResult) {
	t.Helper()
	if step.Completed() {
		_, err := step.Output()
		t.Fatalf("unexpected result: %v", err)
	}
}

func TestGroupResourceUpdatesSettle(t *testing.T) {
	for _, kind := range []string{"scripts", "service"} {
		t.Run(kind, func(t *testing.T) {
			c := fake.NewClientBuilder().Build()
			oc := configGroup(c, "data")
			cr := oc.MarklogicGroup
			reconcile := oc.ReconcileServices
			var obj client.Object = &corev1.Service{}
			key := client.ObjectKey{Namespace: cr.Namespace, Name: cr.Name + "-cluster"}
			if kind == "scripts" {
				reconcile = oc.ReconcileConfigMap
				obj = &corev1.ConfigMap{}
				key.Name = cr.Name + "-scripts"
			}
			get := func() client.Object {
				got := obj.DeepCopyObject().(client.Object)
				if err := c.Get(oc.Ctx, key, got); err != nil {
					t.Fatal(err)
				}
				return got
			}
			requireGroupStep(t, reconcile())
			if kind == "scripts" {
				cm := get().(*corev1.ConfigMap)
				cm.Data = map[string]string{"old": "old"}
				if err := c.Update(oc.Ctx, cm); err != nil {
					t.Fatal(err)
				}
			} else {
				cr.Spec.Service.Annotations = map[string]string{"example.com/label": "val"}
			}
			requireGroupStep(t, reconcile())
			updated := get()
			if kind == "service" && (len(cr.Spec.Service.Annotations) != 1 || updated.GetAnnotations()["example.com/label"] != "val") {
				t.Error("service annotations were not isolated")
			}
			if kind == "scripts" && updated.(*corev1.ConfigMap).Data["old"] != "" {
				t.Fatal("script change not applied")
			}
			requireGroupStep(t, reconcile())
			if get().GetResourceVersion() != updated.GetResourceVersion() {
				t.Error("wrote an unchanged object after an update")
			}
		})
	}
}

func TestGroupLogConfigurationIsolation(t *testing.T) {
	legacy := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "fluent-bit"}, Data: map[string]string{"legacy": "keep"}}
	c := fake.NewClientBuilder().WithObjects(legacy).Build()
	for _, name := range []string{"data", "other"} {
		oc := configGroup(c, name)
		oc.MarklogicGroup.Spec.LogCollection.Outputs = "- name: stdout\n  match: " + name
		requireGroupStep(t, oc.ReconcileFluentBitConfigMap())
	}
	get := func(name string) *corev1.ConfigMap {
		cm := &corev1.ConfigMap{}
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: "test", Name: name}, cm); err != nil {
			t.Fatal(err)
		}
		return cm
	}
	if get("fluent-bit").Data["legacy"] != "keep" {
		t.Error("overwrote legacy or external log configuration")
	}
	for _, name := range []string{"data", "other"} {
		oc := configGroup(c, name)
		cm := get(name + "-fluent-bit")
		if !metav1.IsControlledBy(cm, oc.MarklogicGroup) || !strings.Contains(cm.Data["fluent-bit.yaml"], "match: "+name) {
			t.Fatalf("wrong log config for %s", name)
		}
		volumes := generateVolumes(name, containerParameters{LogCollection: oc.MarklogicGroup.Spec.LogCollection})
		found := false
		for _, v := range volumes {
			if v.Name == "fluent-bit" && v.ConfigMap != nil && v.ConfigMap.Name == cm.Name {
				found = true
			}
		}
		if !found {
			t.Fatal("sidecar did not mount its group configuration")
		}
		oc.MarklogicGroup.UID = "replacement"
		step := oc.ReconcileFluentBitConfigMap()
		if !step.Completed() {
			t.Fatal("took over a foreign config map")
		}
		if _, err := step.Output(); err == nil || get(cm.Name).ResourceVersion != cm.ResourceVersion {
			t.Fatal("failed to reject ownership conflict")
		}
	}
}

func TestFluentBitStdoutYAML(t *testing.T) {
	for _, outputs := range []string{"", "stdout", " stdout\n", "- name: stdout\n  match: \"*\""} {
		oc := configGroup(nil, "data")
		oc.MarklogicGroup.Spec.LogCollection.Outputs = outputs
		config := oc.getFluentBitData()
		var got struct {
			Pipeline struct {
				Outputs []struct{ Name, Match string }
			}
		}
		if err := yaml.Unmarshal([]byte(config["fluent-bit.yaml"]), &got); err != nil || len(got.Pipeline.Outputs) != 1 || got.Pipeline.Outputs[0].Name != "stdout" || got.Pipeline.Outputs[0].Match != "*" {
			t.Errorf("invalid stdout output %q: %v", outputs, err)
		}
	}
}
