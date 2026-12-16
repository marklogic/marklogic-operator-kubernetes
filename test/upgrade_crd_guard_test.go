//go:build upgradee2e

// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package upgradee2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Inject faults on the second definition to detect an early patch of the first.
// A matching pair of foreign owners must also fail the ownership check.
const fakeUpgradeCRDTool = `#!/bin/sh
set -eu
cluster=marklogicclusters.marklogic.progress.com
group=marklogicgroups.marklogic.progress.com
owner=marklogic-operator
ns=marklogic-operator-system
schema=source
deletion=""
crd() {
    printf '{
      "apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition",
      "metadata":{"name":"%s","uid":"uid-%s","resourceVersion":"%s",%s
        "labels":{"app.kubernetes.io/managed-by":"Helm"},
        "annotations":{"helm.sh/resource-policy":"keep","meta.helm.sh/release-name":"%s",
          "meta.helm.sh/release-namespace":"%s"}},
      "spec":{"group":"marklogic.progress.com","scope":"Namespaced",
        "names":{"kind":"%s","plural":"%s"},
        "versions":[{"name":"v1","served":true,"storage":true,
          "schema":{"openAPIV3Schema":{"type":"object","properties":{"%s":{"type":"string"}}}}}]},
      "status":{"storedVersions":["v1"],"conditions":[{"type":"NamesAccepted","status":"True"},
        {"type":"Established","status":"True"}]}
    }\n' "$1" "$1" "$3" "$deletion" "$owner" "$ns" "$2" "${1%%.*}" "$4"
}
case "${0##*/} $1" in
  "helm version")
    case "$FAULT" in
      helm3) echo v3.14.4 ;;
      bad-version) echo v4.invalid ;;
      *) echo v4.0.1 ;;
    esac ;;
  "helm template")
    echo ---
    crd "$cluster" MarklogicCluster 17 "$3"
    echo ---
    crd "$group" MarklogicGroup 42 "$3" ;;
  "kubectl get")
    if [ "$FAULT" = foreign ]; then owner=another-release; fi
    if [ "$FAULT" = clean ]; then exit 0; fi
    rv=17
    if [ -f "$WRITES" ]; then
      if [ "$FAULT" != conflict ] && [ "$FAULT" != changed ]; then
        owner=mlop-upg-cluster-x
        ns=$owner
      fi
      if [ "$3" = "$cluster" ]; then
        owner=mlop-upg-cluster-x
        ns=$owner
        rv=18
        if [ "$FAULT" = changed ]; then rv=19; fi
      fi
    fi
    case "$2 $3" in
      "crd $cluster") crd "$cluster" MarklogicCluster "$rv" "$schema" ;;
      "crd $group")
        schema=source
        case "$FAULT" in
          read) exit 1 ;;
          partial) exit 0 ;;
          manager) deletion='"managedFields":[{"manager":"foreign","operation":"Apply","fieldsType":"FieldsV1","fieldsV1":{"f:spec":{"f:versions":{}}}}],' ;;
          terminating) deletion='"deletionTimestamp":"2026-01-01T00:00:00Z",' ;;
          unknown) schema=other ;;
          mixed) schema=target ;;
        esac
        crd "$group" MarklogicGroup 42 "$schema" ;;
      "$group -A")
        case "$FAULT" in
          list) exit 1 ;;
          missing-items) echo '{}' ;;
          occupied) echo '{"items":[{"metadata":{"name":"existing","namespace":"other"}}]}' ;;
          *) echo '{"items":[]}' ;;
        esac ;;
      "$cluster -A") echo '{"items":[]}' ;;
      *) echo unexpected >> "$WRITES"; exit 2 ;;
    esac ;;
  "kubectl patch")
    printf '%s %s\n' "$3" "$6" >> "$WRITES"
    [ "$2 $4 $5" = "crd --type=merge -p" ] || exit 2
    case "$FAULT $3" in
      "conflict $group"|"changed $group") echo Conflict >&2; exit 1 ;;
    esac
    echo 18 ;;
  *) echo unexpected >> "$WRITES"; exit 2 ;;
esac
`

func TestUpgradeCRDGuard(t *testing.T) {
	const release = "mlop-upg-cluster-x"
	for _, fault := range []string{
		"read", "list", "missing-items", "occupied", "partial", "foreign",
		"terminating", "unknown", "mixed", "none", "conflict", "changed",
		"helm3", "clean", "bad-version", "manager",
	} {
		t.Run(fault, func(t *testing.T) {
			bin := t.TempDir()
			for _, tool := range []string{"helm", "kubectl"} {
				if err := os.WriteFile(filepath.Join(bin, tool), []byte(fakeUpgradeCRDTool), 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)
			t.Setenv("FAULT", fault)
			log := filepath.Join(bin, "writes")
			t.Setenv("WRITES", log)
			r := &upgradeRunner{testingT: t, repoRoot: bin, sourceChart: "source", sourceVersion: "1.3.1", targetChart: "target"}
			plan, err := r.prepareUpgradeCRDs(release, release)
			if _, statErr := os.Stat(log); !os.IsNotExist(statErr) {
				t.Fatal("preparing the CRD plan must be read-only")
			}
			if err == nil {
				gotFlags := strings.Join(plan.helmFlags, " ")
				wantFlags := "--server-side=false"
				if fault == "helm3" || fault == "clean" {
					wantFlags = ""
				}
				if gotFlags != wantFlags {
					t.Fatalf("got Helm flags %q, want %q", gotFlags, wantFlags)
				}
				err = r.adoptUpgradeCRDs(plan)
			}
			if (err == nil) != (fault == "none" || fault == "helm3" || fault == "clean") {
				t.Fatalf("unexpected CRD adoption result: %v", err)
			}
			data, err := os.ReadFile(log)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if fault != "none" && fault != "conflict" && fault != "helm3" && fault != "changed" {
				if len(data) != 0 {
					t.Fatalf("unsafe CRD write: %s", data)
				}
				return
			}
			writes := strings.Split(strings.TrimSpace(string(data)), "\n")
			if fault == "conflict" {
				if len(writes) != 3 || !strings.HasPrefix(writes[2], marklogicCRDs[0]+" ") ||
					!strings.Contains(writes[2], `"resourceVersion":"18"`) ||
					!strings.Contains(writes[2], `"meta.helm.sh/release-name":"marklogic-operator"`) {
					t.Fatalf("expected a conditional rollback after second patch conflict, got %q", writes)
				}
				writes = writes[:2]
			}
			if len(writes) != 2 {
				t.Fatalf("expected exactly two patch attempts, got %q", writes)
			}
			if fault == "none" {
				if err := r.verifyUpgradeCRDs(plan, plan.source); err != nil {
					t.Fatal(err)
				}
				if err := r.verifyUpgradeCRDs(plan, plan.target); err == nil {
					t.Fatal("accepted the baseline spec after a candidate upgrade")
				}
				plan.live[marklogicCRDs[1]].UID = "replaced"
				if err := r.verifyUpgradeCRDs(plan, plan.source); err == nil {
					t.Fatal("accepted a replacement CRD")
				}
			}
			for i, rv := range []string{"17", "42"} {
				name, body, _ := strings.Cut(writes[i], " ")
				var patch map[string]metav1.ObjectMeta
				if err := json.Unmarshal([]byte(body), &patch); err != nil {
					t.Fatal(err)
				}
				meta := patch["metadata"]
				if name != marklogicCRDs[i] || len(patch) != 1 || string(meta.UID) != "uid-"+name || meta.ResourceVersion != rv ||
					meta.Labels["app.kubernetes.io/managed-by"] != "Helm" ||
					meta.Annotations["meta.helm.sh/release-name"] != release || meta.Annotations["meta.helm.sh/release-namespace"] != release {
					t.Fatalf("expected a metadata-only patch with identity preconditions, got %s", writes[i])
				}
			}
		})
	}
}
