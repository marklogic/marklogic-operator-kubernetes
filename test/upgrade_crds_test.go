//go:build upgradee2e

// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package upgradee2e

import (
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apimachinery/pkg/util/yaml"
)

const (
	managedBy        = "app.kubernetes.io/managed-by"
	releaseName      = "meta.helm.sh/release-name"
	releaseNamespace = "meta.helm.sh/release-namespace"
)

// Keep the full spec, including fields unknown to this version of the Go client.
type upgradeCRD struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              map[string]any                                 `json:"spec"`
	Status            apiextensionsv1.CustomResourceDefinitionStatus `json:"status"`
}

type upgradeCRDs map[string]*upgradeCRD

type upgradeCRDPlan struct {
	owner                releaseRef
	source, target, live upgradeCRDs
	helmFlags            []string
}

func (d *upgradeCRD) owner() releaseRef {
	return releaseRef{d.Annotations[releaseName], d.Annotations[releaseNamespace]}
}

func (d *upgradeCRD) validate(name string) error {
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

func (r *upgradeRunner) renderUpgradeCRDs(owner releaseRef, chart, version string) (upgradeCRDs, error) {
	args := []string{"template", owner.name, chart, "--namespace", owner.namespace,
		"--show-only", "templates/marklogiccluster-crd.yaml", "--show-only", "templates/marklogicgroup-crd.yaml"}
	if version != "" {
		args = append(args, "--version", version)
	}
	out, err := r.execute(nil, false, "helm", args...)
	if err != nil {
		return nil, fmt.Errorf("render CRDs for %s: %w", chart, err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(out), 4096)
	defs := upgradeCRDs{}
	for {
		var d upgradeCRD
		if err := decoder.Decode(&d); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode CRDs for %s: %w", chart, err)
		}
		if defs[d.Name] != nil {
			return nil, fmt.Errorf("duplicate CRD in %s", chart)
		}
		defs[d.Name] = &d
	}
	for _, name := range marklogicCRDs {
		if defs[name] == nil {
			return nil, fmt.Errorf("missing CRD %s in %s", name, chart)
		}
		if err := defs[name].validate(name); err != nil {
			return nil, err
		}
	}
	if len(defs) != len(marklogicCRDs) {
		return nil, fmt.Errorf("unexpected extra manifests in CRD templates for %s", chart)
	}
	return defs, nil
}

func (r *upgradeRunner) liveUpgradeCRDs() (upgradeCRDs, error) {
	defs := upgradeCRDs{}
	for _, name := range marklogicCRDs {
		out, err := r.execute(nil, false, "kubectl", "get", "crd", name, "--ignore-not-found", "--show-managed-fields", "-o", "json")
		if err != nil {
			return nil, fmt.Errorf("read CRD %s: %w", name, err)
		}
		if strings.TrimSpace(out) == "" {
			continue
		}
		var d upgradeCRD
		if err := json.Unmarshal([]byte(out), &d); err != nil {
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

func (defs upgradeCRDs) matches(expected upgradeCRDs) bool {
	for _, name := range marklogicCRDs {
		if defs[name] == nil || expected[name] == nil || !reflect.DeepEqual(defs[name].Spec, expected[name].Spec) {
			return false
		}
	}
	return true
}

func (d *upgradeCRD) knownOwner() bool {
	owner := d.owner()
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
	if owner == (releaseRef{}) && d.Labels[managedBy] == "" {
		return kustomize
	}
	return d.Labels[managedBy] == "Helm" && (owner == (releaseRef{"marklogic-operator", "marklogic-operator-system"}) ||
		(owner.name == owner.namespace && matchesUpgradeReleaseName(owner.name, "")))
}

// The dedicated test cluster may retain the previous suite's empty definitions.
// Check both before registering cleanup or taking ownership of either one.
func (r *upgradeRunner) prepareUpgradeCRDs(release, namespace string) (*upgradeCRDPlan, error) {
	p := &upgradeCRDPlan{owner: releaseRef{release, namespace}}
	var err error
	if p.source, err = r.renderUpgradeCRDs(p.owner, r.sourceChart, r.sourceVersion); err != nil {
		return nil, err
	}
	if p.target, err = r.renderUpgradeCRDs(p.owner, r.targetChart, ""); err != nil {
		return nil, err
	}
	if p.live, err = r.liveUpgradeCRDs(); err != nil || len(p.live) == 0 {
		return p, err
	}
	if !p.live.matches(p.source) && !p.live.matches(p.target) {
		return nil, fmt.Errorf("retained CRDs do not match a single source or target chart")
	}
	for _, name := range marklogicCRDs {
		d := p.live[name]
		if !d.knownOwner() || d.owner() != p.live[marklogicCRDs[0]].owner() {
			return nil, fmt.Errorf("unrecognized or inconsistent CRD ownership for %s", name)
		}
	}
	if err := r.checkEmptyUpgradeCRDs(); err != nil {
		return nil, err
	}
	output, err := r.execute(nil, false, "helm", "version", "--template", "{{.Version}}")
	if err != nil {
		return nil, fmt.Errorf("check Helm version: %w", err)
	}
	helmVersion, err := version.ParseSemantic(strings.TrimSpace(output))
	if err != nil {
		return nil, fmt.Errorf("invalid Helm version: %w", err)
	}
	switch helmVersion.Major() {
	case 4:
		// The fresh suite uses kubectl SSA. Changing Helm annotations alone
		// cannot transfer field ownership of spec.versions for the baseline.
		p.helmFlags = []string{"--server-side=false"}
	case 3:
		// Helm 3 uses client-side updates and has no --server-side flag.
	default:
		return nil, fmt.Errorf("unsupported Helm version for retained CRDs")
	}
	return p, nil
}

func (r *upgradeRunner) checkEmptyUpgradeCRDs() error {
	for _, name := range marklogicCRDs {
		out, err := r.execute(nil, false, "kubectl", "get", name, "-A", "-o", "json")
		var list struct {
			Items []json.RawMessage `json:"items"`
		}
		if err != nil || json.Unmarshal([]byte(out), &list) != nil || list.Items == nil || len(list.Items) != 0 {
			return fmt.Errorf("cannot confirm %s has zero instances across all namespaces", name)
		}
	}
	return nil
}

// Patch only the three ownership keys, conditioned on the exact object read.
// A nil value in a merge patch removes a key that was absent before adoption.
func (r *upgradeRunner) patchCRDOwner(d *upgradeCRD, rv string, owner releaseRef) (string, error) {
	var manager, release, namespace any
	if owner.name != "" {
		manager, release, namespace = "Helm", owner.name, owner.namespace
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"uid": d.UID, "resourceVersion": rv,
		"labels":      map[string]any{managedBy: manager},
		"annotations": map[string]any{releaseName: release, releaseNamespace: namespace},
	}})
	if err != nil {
		return "", err
	}
	out, err := r.execute(nil, false, "kubectl", "patch", "crd", d.Name, "--type=merge", "-p", string(patch),
		"-o", "jsonpath={.metadata.resourceVersion}")
	if err != nil || strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("could not confirm CRD ownership patch for %s; inspect both definitions", d.Name)
	}
	return strings.TrimSpace(out), nil
}

func (r *upgradeRunner) adoptUpgradeCRDs(p *upgradeCRDPlan) error {
	if len(p.live) == 0 {
		return nil
	}
	if err := r.checkEmptyUpgradeCRDs(); err != nil {
		return err
	}
	first, second := p.live[marklogicCRDs[0]], p.live[marklogicCRDs[1]]
	rv, err := r.patchCRDOwner(first, first.ResourceVersion, p.owner)
	if err != nil {
		return err
	}
	if _, err := r.patchCRDOwner(second, second.ResourceVersion, p.owner); err != nil {
		// A timeout can also mean a successful write. Only restore the first
		// object when the second still has its old owner and neither UID changed.
		live, readErr := r.liveUpgradeCRDs()
		if readErr == nil && live.matches(p.live) && live[first.Name].UID == first.UID &&
			live[first.Name].ResourceVersion == rv && live[first.Name].owner() == p.owner &&
			live[second.Name].UID == second.UID && live[second.Name].owner() == second.owner() {
			if _, rollbackErr := r.patchCRDOwner(first, rv, first.owner()); rollbackErr != nil {
				return fmt.Errorf("%w; rollback failed: %v", err, rollbackErr)
			}
		}
		return err
	}
	return nil
}

func (r *upgradeRunner) verifyUpgradeCRDs(p *upgradeCRDPlan, expected upgradeCRDs) error {
	live, err := r.liveUpgradeCRDs()
	if err != nil {
		return err
	}
	if len(expected) == 0 && len(live) == 0 {
		return nil
	}
	if !live.matches(expected) {
		return fmt.Errorf("live MarkLogic CRDs do not match the rendered chart")
	}
	for name, d := range live {
		if d.owner() != p.owner || !d.knownOwner() || (p.live[name] != nil && p.live[name].UID != d.UID) {
			return fmt.Errorf("CRD %s ownership or UID changed", name)
		}
	}
	p.live = live
	return nil
}

func (r *upgradeRunner) installUpgradeBaseline(p *upgradeCRDPlan) {
	// Namespace creation can take time. Recheck identity, schema and all
	// instances immediately before allowing Helm to restore the old schema.
	if err := r.verifyUpgradeCRDs(p, p.live); err != nil {
		r.testingT.Fatalf("before baseline install: %v", err)
	}
	if len(p.live) != 0 {
		if err := r.checkEmptyUpgradeCRDs(); err != nil {
			r.testingT.Fatal(err)
		}
	}
	args := []string{"upgrade", "--install", p.owner.name, r.sourceChart, "--version", r.sourceVersion,
		"--namespace", p.owner.namespace, "--create-namespace", "--wait", "--timeout", r.helmTimeout}
	r.runCommand("helm", append(args, p.helmFlags...)...)
	if err := r.verifyUpgradeCRDs(p, p.source); err != nil {
		r.testingT.Fatalf("baseline CRDs: %v", err)
	}
	r.testingT.Log("Verified both baseline CRD specs, ownership and UIDs before creating workloads")
}

func (r *upgradeRunner) upgradeToCandidate(p *upgradeCRDPlan, scope, watchCSV string) {
	if err := r.verifyUpgradeCRDs(p, p.source); err != nil {
		r.testingT.Fatalf("before candidate upgrade: %v", err)
	}
	args := r.buildTargetUpgradeArgs(p.owner.name, p.owner.namespace, scope, watchCSV)
	r.runCommand("helm", append(args, p.helmFlags...)...)
	if err := r.verifyUpgradeCRDs(p, p.target); err != nil {
		r.testingT.Fatalf("candidate CRDs: %v", err)
	}
	r.testingT.Log("Verified both candidate CRD specs, ownership and unchanged UIDs")
}
