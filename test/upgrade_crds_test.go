//go:build upgradee2e

// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package upgradee2e

import (
	"encoding/json"
	"fmt"
	"strings"

	testutils "github.com/marklogic/marklogic-operator-kubernetes/test/utils"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
)

type upgradeCRDPlan struct {
	owner                releaseRef
	source, target, live testutils.MarkLogicCRDs
	helmFlags            []string
}

func (p *upgradeCRDPlan) ownerKey() types.NamespacedName {
	return types.NamespacedName{Name: p.owner.name, Namespace: p.owner.namespace}
}

func (r *upgradeRunner) renderUpgradeCRDs(owner releaseRef, chart, version string) (testutils.MarkLogicCRDs, error) {
	args := []string{"template", owner.name, chart, "--namespace", owner.namespace,
		"--show-only", "templates/marklogiccluster-crd.yaml", "--show-only", "templates/marklogicgroup-crd.yaml"}
	if version != "" {
		args = append(args, "--version", version)
	}
	out, err := r.execute(nil, false, "helm", args...)
	if err != nil {
		return nil, fmt.Errorf("render CRDs for %s: %w", chart, err)
	}
	return testutils.DecodeMarkLogicCRDs(out)
}

func (r *upgradeRunner) liveUpgradeCRDs() (testutils.MarkLogicCRDs, error) {
	return testutils.ReadMarkLogicCRDs(func(name string) ([]byte, error) {
		out, err := r.execute(nil, false, "kubectl", "get", "crd", name, "--ignore-not-found", "--show-managed-fields", "-o", "json")
		return []byte(strings.TrimSpace(out)), err
	})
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
	if !p.live.Matches(p.source) && !p.live.Matches(p.target) {
		return nil, fmt.Errorf("retained CRDs do not match a single source or target chart")
	}
	if err := p.live.CheckOwners(); err != nil {
		return nil, err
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

func (r *upgradeRunner) adoptUpgradeCRDs(p *upgradeCRDPlan) error {
	if len(p.live) == 0 {
		return nil
	}
	if err := r.checkEmptyUpgradeCRDs(); err != nil {
		return err
	}
	return p.live.Adopt(p.ownerKey(), func(name string, patch []byte) (string, error) {
		out, err := r.execute(nil, false, "kubectl", "patch", "crd", name, "--type=merge", "-p", string(patch), "-o", "jsonpath={.metadata.resourceVersion}")
		return strings.TrimSpace(out), err
	}, r.liveUpgradeCRDs)
}

func (r *upgradeRunner) verifyUpgradeCRDs(p *upgradeCRDPlan, expected testutils.MarkLogicCRDs) error {
	live, err := r.liveUpgradeCRDs()
	if err != nil {
		return err
	}
	if len(expected) == 0 && len(live) == 0 {
		return nil
	}
	if !live.Matches(expected) {
		return fmt.Errorf("live MarkLogic CRDs do not match the rendered chart")
	}
	for name, d := range live {
		if d.Owner() != p.ownerKey() || !d.KnownOwner() || (p.live[name] != nil && p.live[name].UID != d.UID) {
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
