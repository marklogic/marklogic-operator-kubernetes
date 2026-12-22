// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package utils

import (
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
)

var marklogicCRDs = []string{"marklogicclusters.marklogic.progress.com", "marklogicgroups.marklogic.progress.com"}

const (
	managedBy        = "app.kubernetes.io/managed-by"
	releaseName      = "meta.helm.sh/release-name"
	releaseNamespace = "meta.helm.sh/release-namespace"
)

// Keep the full spec, including fields unknown to this version of the Go client.
// Use explicit wire fields here. Embedding TypeMeta alongside ObjectMeta makes
// controller-gen discover this test snapshot as an additional API kind.
type MarkLogicCRD struct {
	APIVersion        string `json:"apiVersion"`
	Kind              string `json:"kind"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              map[string]any                                 `json:"spec"`
	Status            apiextensionsv1.CustomResourceDefinitionStatus `json:"status"`
}

type MarkLogicCRDs map[string]*MarkLogicCRD

func (d *MarkLogicCRD) Owner() types.NamespacedName {
	return types.NamespacedName{Name: d.Annotations[releaseName], Namespace: d.Annotations[releaseNamespace]}
}

func (d *MarkLogicCRD) validate(name string) error {
	versions, _ := d.Spec["versions"].([]any)
	if d.APIVersion != "apiextensions.k8s.io/v1" || d.Kind != "CustomResourceDefinition" || d.Name != name ||
		d.Annotations["helm.sh/resource-policy"] != "keep" || d.Spec["group"] != "marklogic.progress.com" ||
		d.Spec["scope"] != "Namespaced" || len(versions) != 1 {
		return fmt.Errorf("invalid or unprotected CRD %s", name)
	}
	version, _ := versions[0].(map[string]any)
	if version["name"] != "v1" || version["served"] != true || version["storage"] != true {
		return fmt.Errorf("unexpected API version for %s", name)
	}
	// The API server defaults this one field on both published charts.
	if reflect.DeepEqual(d.Spec["conversion"], map[string]any{"strategy": "None"}) {
		delete(d.Spec, "conversion")
	}
	return nil
}

func DecodeMarkLogicCRDs(out string) (MarkLogicCRDs, error) {
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(out), 4096)
	defs := MarkLogicCRDs{}
	for {
		var d MarkLogicCRD
		if err := decoder.Decode(&d); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode CRDs: %w", err)
		}
		if defs[d.Name] != nil {
			return nil, fmt.Errorf("duplicate CRD in render")
		}
		defs[d.Name] = &d
	}
	for _, name := range marklogicCRDs {
		if defs[name] == nil {
			return nil, fmt.Errorf("missing CRD %s in render", name)
		}
		if err := defs[name].validate(name); err != nil {
			return nil, err
		}
	}
	if len(defs) != len(marklogicCRDs) {
		return nil, fmt.Errorf("unexpected extra manifests in CRD templates")
	}
	return defs, nil
}

// ReadMarkLogicCRDs accepts a missing pair but never a partial or unready pair.
// get must return the complete API object, including managed fields, or nil for NotFound.
func ReadMarkLogicCRDs(get func(string) ([]byte, error)) (MarkLogicCRDs, error) {
	defs := MarkLogicCRDs{}
	for _, name := range marklogicCRDs {
		out, err := get(name)
		if err != nil {
			return nil, fmt.Errorf("read CRD %s: %w", name, err)
		}
		if len(out) == 0 {
			continue
		}
		var d MarkLogicCRD
		if err := json.Unmarshal(out, &d); err != nil {
			return nil, fmt.Errorf("decode CRD %s: %w", name, err)
		}
		if err := d.validate(name); err != nil {
			return nil, err
		}
		ready := map[apiextensionsv1.CustomResourceDefinitionConditionType]bool{}
		for _, c := range d.Status.Conditions {
			ready[c.Type] = c.Status == apiextensionsv1.ConditionTrue
		}
		if d.UID == "" || d.ResourceVersion == "" || d.DeletionTimestamp != nil || len(d.Finalizers) != 0 ||
			len(d.OwnerReferences) != 0 || !ready[apiextensionsv1.Established] || !ready[apiextensionsv1.NamesAccepted] ||
			!reflect.DeepEqual(d.Status.StoredVersions, []string{"v1"}) {
			return nil, fmt.Errorf("unsafe or unready CRD %s", name)
		}
		defs[name] = &d
	}
	if len(defs) != 0 && len(defs) != len(marklogicCRDs) {
		return nil, fmt.Errorf("incomplete MarkLogic CRD pair")
	}
	return defs, nil
}

func (defs MarkLogicCRDs) Matches(expected MarkLogicCRDs) bool {
	for _, name := range marklogicCRDs {
		if defs[name] == nil || expected[name] == nil || !reflect.DeepEqual(defs[name].Spec, expected[name].Spec) {
			return false
		}
	}
	return true
}

func (d *MarkLogicCRD) KnownOwner() bool {
	owner := d.Owner()
	kustomize := false
	for _, field := range d.ManagedFields {
		if field.FieldsV1 == nil {
			continue
		}
		var fields struct {
			Spec map[string]json.RawMessage `json:"f:spec"`
		}
		if json.Unmarshal(field.FieldsV1.Raw, &fields) != nil {
			return false
		}
		if fields.Spec["f:versions"] == nil || field.Manager == "helm" {
			continue
		}
		if field.Manager != "kubectl" || field.Operation != metav1.ManagedFieldsOperationApply {
			return false
		}
		kustomize = true
	}
	if owner == (types.NamespacedName{}) && d.Labels[managedBy] == "" {
		return kustomize
	}
	return d.Labels[managedBy] == "Helm" && knownHelmOwner(owner)
}

func knownHelmOwner(owner types.NamespacedName) bool {
	if owner.Name == "marklogic-operator" && owner.Namespace == "marklogic-operator-system" {
		return true
	}
	return owner.Name == owner.Namespace && (strings.HasPrefix(owner.Name, "mlop-upg-cluster-") || strings.HasPrefix(owner.Name, "mlop-upg-ns-"))
}

func (defs MarkLogicCRDs) CheckOwners() error {
	for _, name := range marklogicCRDs {
		d := defs[name]
		if d == nil || !d.KnownOwner() || d.Owner() != defs[marklogicCRDs[0]].Owner() {
			return fmt.Errorf("unrecognized or inconsistent CRD ownership for %s", name)
		}
	}
	return nil
}

// Patch only the three ownership keys, conditioned on the exact object read.
// A nil value in a merge patch removes a key that was absent before adoption.
func (d *MarkLogicCRD) ownerPatch(rv string, owner types.NamespacedName) ([]byte, error) {
	var manager, release, namespace any
	if owner.Name != "" {
		manager, release, namespace = "Helm", owner.Name, owner.Namespace
	}
	return json.Marshal(map[string]any{"metadata": map[string]any{
		"uid": d.UID, "resourceVersion": rv,
		"labels":      map[string]any{managedBy: manager},
		"annotations": map[string]any{releaseName: release, releaseNamespace: namespace},
	}})
}

// Adopt changes only ownership metadata. Never undo an unconfirmed write:
// a timeout may mean the API server committed a change but its response was lost.
func (defs MarkLogicCRDs) Adopt(owner types.NamespacedName, write func(name string, data []byte) (string, error), read func() (MarkLogicCRDs, error)) error {
	if err := defs.CheckOwners(); err != nil {
		return err
	}
	if !knownHelmOwner(owner) {
		return fmt.Errorf("unrecognized target CRD owner %s", owner)
	}
	first, second := defs[marklogicCRDs[0]], defs[marklogicCRDs[1]]
	if first.Owner() == owner {
		return nil
	}
	patch := func(d *MarkLogicCRD, rv string, to types.NamespacedName) (string, error) {
		data, err := d.ownerPatch(rv, to)
		if err != nil {
			return "", err
		}
		version, err := write(d.Name, data)
		if err != nil {
			return "", fmt.Errorf("could not confirm CRD ownership patch for %s; inspect both definitions: %w", d.Name, err)
		}
		if version == "" {
			return "", fmt.Errorf("missing version after CRD ownership patch for %s; inspect both definitions", d.Name)
		}
		return version, nil
	}
	rv, err := patch(first, first.ResourceVersion, owner)
	if err != nil {
		return err
	}
	if _, err := patch(second, second.ResourceVersion, owner); err != nil {
		live, readErr := read()
		unchanged := func(d *MarkLogicCRD, version string, want types.NamespacedName) bool {
			got := live[d.Name]
			return got.UID == d.UID && got.ResourceVersion == version && got.Owner() == want && got.KnownOwner()
		}
		if readErr != nil || !live.Matches(defs) || !unchanged(first, rv, owner) || !unchanged(second, second.ResourceVersion, second.Owner()) {
			return fmt.Errorf("%w; ownership changed or could not be verified, refusing rollback", err)
		}
		if _, rollbackErr := patch(first, rv, first.Owner()); rollbackErr != nil {
			return fmt.Errorf("%w; rollback failed: %v", err, rollbackErr)
		}
		return err
	}
	return nil
}
