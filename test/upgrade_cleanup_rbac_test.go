//go:build upgradee2e

// Copyright (c) 2024-2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package upgradee2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const fakeKubectl = `#!/bin/bash
echo "kubectl $*" >> "$FAKE_LOG"
case "$1 $2" in
  "create namespace")
    [ "$3" = "existing" ] && exit 1
    [[ "$*" = *"{.metadata.uid}"* ]] || exit 2
    [ "$FAKE_FAULT" = "lost UID" ] || echo "uid-$3" ;;
  "get namespace")
    echo 'Warning: test client warning' >&2
    if [[ "$*" == *"-o json" ]] && [ ! -f "$FAKE_LOG.deleted-$3" ]; then
      uid="uid-$3"
      [ "$FAKE_FAULT" = "$3" ] && uid=replacement
      printf '{"metadata":{"name":"%s","uid":"%s","resourceVersion":"31"}}' "$3" "$uid"
    fi ;;
  "get ns")
    [ -n "$FAKE_NS_FAIL" ] && exit 1
    [[ "$*" = *"{.metadata.uid}"* ]] || exit 2
    printf '%b' "$FAKE_NS_LIST" ;;
  "get clusterrole"|"get clusterrolebinding")
    if [ "$UPGRADE_CLEANUP_HELPER" = "preflight" ]; then
      [[ " $* " == *" --ignore-not-found "* ]] || exit 2
      [ "$FAKE_RBAC_OWNER" = "unreadable" ] && exit 1
      printf '%s' "$FAKE_RBAC_OWNER"
    elif [ -n "$FAKE_RBAC_OWNER" ]; then
      printf '{"metadata":{"name":"%s","uid":"uid-%s","resourceVersion":"52","annotations":{"meta.helm.sh/release-namespace":"%s","meta.helm.sh/release-name":"%s"}}}' "$3" "$3" "${FAKE_RBAC_OWNER%/*}" "${FAKE_RBAC_OWNER#*/}"
    fi ;;
  "delete --raw")
    [[ "$4 $5" = "-f -" ]] || exit 2
    name=${3##*/}
    if [[ "$3" = /api/v1/namespaces/* ]]; then rv=31; else rv=52; fi
    IFS= read -r body || :
    if [[ "$body" != *'"preconditions":{'* || "$body" != *"\"uid\":\"uid-$name\""* || "$body" != *"\"resourceVersion\":\"$rv\""* ]]; then
      echo "unsafe conditional delete" >> "$FAKE_LOG"
      exit 2
    fi
    # Simulate a replacement after GET but before the API handles DELETE.
    [ "$FAKE_FAULT" = "conflict-$name" ] && exit 1
    : > "$FAKE_LOG.deleted-$name" ;;
  "get secrets") printf '%s' "$FAKE_HELM_SECRETS" ;;
esac
exit 0
`

const fakeHelm = `#!/bin/bash
echo "helm $*" >> "$FAKE_LOG"
case "$1" in
  list)
    [ -n "$FAKE_HELM_FAIL" ] && exit 1
    # Helm 4 rejects --all. Helm 3 needs explicit states to include pending releases.
    [[ " $* " != *" --all "* ]] || exit 2
    for flag in -A --deployed --failed --pending --superseded --uninstalled --uninstalling "--max 0"; do
      [[ " $* " == *" $flag "* ]] || exit 2
    done
    printf '%s' "$FAKE_HELM_LIST" ;;
  uninstall)
    [ -n "$FAKE_UNINSTALL_FAIL" ] && exit 1 ;;
esac
exit 0
`

const (
	upgradeRelease   = "mlop-upg-cluster-x mlop-upg-cluster-x 2"
	upgradeOwner     = "mlop-upg-cluster-x/mlop-upg-cluster-x"
	upgradeNamespace = "mlop-upg-cluster-x uid-mlop-upg-cluster-x\nml-upg-base-x uid-ml-upg-base-x\n"
)

// TestCleanupFakeCLIHelper is the child process for TestCleanupFailsClosed; it only runs there.
func TestCleanupFakeCLIHelper(t *testing.T) {
	mode := os.Getenv("UPGRADE_CLEANUP_HELPER")
	if mode == "" {
		t.Skip("helper process for TestCleanupFailsClosed")
	}
	r := newUpgradeRunner(t)
	if mode == "collision" {
		r.keepResources = false
		r.createScenarioNamespaces("cluster", "mlop-upg-cluster-x", "ml-upg-base-x", "existing", "later")
		return
	}
	if mode == "preflight" {
		r.verifyClusterIsClean()
		return
	}
	if mode == "scenario" {
		r.keepResources = true // invoke cleanup explicitly below
		r.createScenarioNamespaces("cluster", "mlop-upg-cluster-x", "ml-upg-base-x")
		r.current.release = "mlop-upg-cluster-x"
		if os.Getenv("FAKE_FAULT") == "foreign release" {
			r.current.release = "unrelated"
		}
		r.appendCurrentNamespaces("ml-cluster-test", "loki", "grafana", "ml-dynamic-host")
		r.cleanupCurrentScenario()
		return
	}
	r.cleanupUpgradeTestResources()
}

// TestCleanupFailsClosed runs cleanup against fake kubectl and helm binaries in a child process.
// The operator RBAC names are shared by every install, and the release list is what separates
// operator namespaces from workload namespaces, so cleanup must only delete what it can attribute
// to an upgrade-test release and must fail, rather than guess, when a lookup or uninstall fails.
func TestCleanupFailsClosed(t *testing.T) {
	rbacDeletes := len(operatorClusterRoles) + len(operatorClusterRoleBindings)
	for _, tc := range []struct {
		name, mode, helmList, nsList, owner string
		helmSecrets, fault                  string
		helmFails, nsFails, uninstallFails  bool
		wantFail                            bool
		wantRBACDeletes                     int
		wantCalls, forbidCalls              []string
	}{
		{name: "workload namespace collision", mode: "collision", wantFail: true,
			wantCalls:   []string{"create namespace existing", "delete --raw /api/v1/namespaces/ml-upg-base-x", "delete --raw /api/v1/namespaces/mlop-upg-cluster-x"},
			forbidCalls: []string{"delete --raw /api/v1/namespaces/existing", "create namespace later", "delete --raw /api/v1/namespaces/later", "helm uninstall"}},
		{name: "replaced workload", mode: "scenario", fault: "ml-upg-base-x", wantFail: true,
			wantCalls: []string{"get namespace ml-upg-base-x"}, forbidCalls: []string{"kubectl delete", "helm uninstall"}},
		{name: "replaced operator", mode: "scenario", fault: "mlop-upg-cluster-x", wantFail: true,
			wantCalls: []string{"get namespace mlop-upg-cluster-x"}, forbidCalls: []string{"helm uninstall", "namespaces/mlop-upg-cluster-x"}},
		{name: "standalone namespace replacement", helmList: upgradeRelease, nsList: upgradeNamespace, fault: "mlop-upg-cluster-x", wantFail: true,
			forbidCalls: []string{"helm uninstall", "namespaces/mlop-upg-cluster-x"}},
		{name: "wrong release for scenario", mode: "scenario", fault: "foreign release", wantFail: true,
			forbidCalls: []string{"helm uninstall", "namespaces/mlop-upg-cluster-x"}},
		{name: "standalone uninstall leaves another release", helmList: upgradeRelease, nsList: upgradeNamespace, helmSecrets: "secret/sh.helm.release.v1.other.v1", wantFail: true,
			wantCalls: []string{"helm uninstall"}, forbidCalls: []string{"namespaces/mlop-upg-cluster-x"}},
		{name: "scenario uninstall leaves another release", mode: "scenario", helmSecrets: "secret/sh.helm.release.v1.other.v1", wantFail: true,
			wantCalls: []string{"helm uninstall"}, forbidCalls: []string{"namespaces/mlop-upg-cluster-x"}},
		{name: "missing operator identity", helmList: upgradeRelease, wantFail: true,
			forbidCalls: []string{"kubectl delete", "helm uninstall"}},
		{name: "ambiguous namespace creation", mode: "scenario", fault: "lost UID", wantFail: true,
			forbidCalls: []string{"kubectl delete", "helm uninstall"}},
		{name: "workload delete conflict", mode: "scenario", fault: "conflict-ml-upg-base-x", wantFail: true,
			wantCalls: []string{"delete --raw /api/v1/namespaces/ml-upg-base-x"}, forbidCalls: []string{"helm uninstall"}},
		{name: "binding delete conflict", mode: "scenario", owner: upgradeOwner, fault: "conflict-marklogic-operator-manager-rolebinding",
			wantFail: true, wantRBACDeletes: rbacDeletes, wantCalls: []string{"delete --raw /apis/rbac.authorization.k8s.io/v1/clusterrolebindings/marklogic-operator-manager-rolebinding"}},
		{name: "upgrade preflight clean", mode: "preflight", helmList: "unrelated",
			wantCalls: []string{"helm list -A", " -q"}, forbidCalls: []string{"kubectl delete", "helm uninstall"}},
		{name: "upgrade preflight RBAC unreadable", mode: "preflight", owner: "unreadable", wantFail: true,
			wantCalls: []string{"kubectl get clusterrole "}, forbidCalls: []string{"helm list", "kubectl delete", "helm uninstall"}},
		{name: "upgrade preflight retained release", mode: "preflight", helmList: "mlop-upg-ns-x", wantFail: true,
			wantCalls: []string{"helm list -A"}, forbidCalls: []string{"kubectl delete", "helm uninstall"}},
		{name: "ordinary operator install", helmList: "marklogic-operator marklogic-operator-system 1",
			owner: "marklogic-operator-system/marklogic-operator", forbidCalls: []string{"delete --raw /apis/rbac.authorization.k8s.io/v1/clusterrole"}},
		{name: "kustomize install without Helm metadata", owner: "/", forbidCalls: []string{"delete --raw /apis/rbac.authorization.k8s.io/v1/clusterrole"}},
		{name: "upgrade-test release", helmList: upgradeRelease, nsList: upgradeNamespace, owner: upgradeOwner,
			wantRBACDeletes: rbacDeletes,
			wantCalls:       []string{"kubectl delete --raw /api/v1/namespaces/ml-upg-base-x", "helm uninstall", "kubectl delete --raw /api/v1/namespaces/mlop-upg-cluster-x"}},
		{name: "helm list fails", helmFails: true, nsList: upgradeNamespace, owner: upgradeOwner, wantFail: true,
			forbidCalls: []string{"kubectl delete", "helm uninstall"}},
		{name: "malformed helm list", helmList: "mlop-upg-cluster-x", nsList: upgradeNamespace, wantFail: true,
			forbidCalls: []string{"kubectl delete", "helm uninstall"}},
		{name: "namespace list fails", helmList: upgradeRelease, nsFails: true, owner: upgradeOwner, wantFail: true,
			forbidCalls: []string{"kubectl delete", "helm uninstall"}},
		{name: "helm uninstall fails", helmList: upgradeRelease, nsList: upgradeNamespace, owner: upgradeOwner,
			uninstallFails: true, wantFail: true,
			wantCalls:   []string{"kubectl delete --raw /api/v1/namespaces/ml-upg-base-x"},
			forbidCalls: []string{"delete --raw /apis/rbac.authorization.k8s.io/v1/clusterrole", "kubectl delete --raw /api/v1/namespaces/mlop-upg-cluster-x"}},
		{name: "helm list omits a pending release", nsList: upgradeNamespace, owner: upgradeOwner,
			helmSecrets: "secret/sh.helm.release.v1.mlop-upg-cluster-x.v2", wantFail: true,
			wantCalls:   []string{"kubectl delete --raw /api/v1/namespaces/ml-upg-base-x"},
			forbidCalls: []string{"kubectl delete --raw /api/v1/namespaces/mlop-upg-cluster-x", "delete --raw /apis/rbac.authorization.k8s.io/v1/clusterrole", "helm uninstall"}},
		{name: "operator namespace without release records", nsList: upgradeNamespace, owner: upgradeOwner,
			wantCalls:   []string{"kubectl delete --raw /api/v1/namespaces/ml-upg-base-x", "kubectl delete --raw /api/v1/namespaces/mlop-upg-cluster-x"},
			forbidCalls: []string{"delete --raw /apis/rbac.authorization.k8s.io/v1/clusterrole", "helm uninstall"}},
		{name: "scenario uninstall fails", mode: "scenario", owner: upgradeOwner, uninstallFails: true, wantFail: true,
			wantCalls:   []string{"kubectl delete --raw /api/v1/namespaces/ml-upg-base-x"},
			forbidCalls: []string{"delete --raw /apis/rbac.authorization.k8s.io/v1/clusterrole", "kubectl delete --raw /api/v1/namespaces/mlop-upg-cluster-x"}},
		{name: "scenario cleanup", mode: "scenario", owner: upgradeOwner, wantRBACDeletes: rbacDeletes,
			wantCalls: []string{"helm uninstall", "kubectl delete --raw /api/v1/namespaces/mlop-upg-cluster-x",
				"get namespace ml-cluster-test", "get namespace loki", "get namespace grafana"},
			forbidCalls: []string{"delete --raw /api/v1/namespaces/ml-cluster-test", "delete --raw /api/v1/namespaces/loki", "delete --raw /api/v1/namespaces/grafana"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			for name, script := range map[string]string{"kubectl": fakeKubectl, "helm": fakeHelm} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			log := filepath.Join(bin, "calls.log")
			flag := func(b bool) string {
				if b {
					return "1"
				}
				return ""
			}
			mode := tc.mode
			if mode == "" {
				mode = "standalone"
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestCleanupFakeCLIHelper$", "-test.count=1")
			// Only the fake CLIs are reachable, so the child can never touch a real cluster.
			cmd.Env = []string{"PATH=" + bin, "UPGRADE_CLEANUP_HELPER=" + mode,
				"FAKE_LOG=" + log, "FAKE_FAULT=" + tc.fault, "FAKE_RBAC_OWNER=" + tc.owner, "FAKE_HELM_LIST=" + tc.helmList, "FAKE_NS_LIST=" + tc.nsList,
				"FAKE_HELM_FAIL=" + flag(tc.helmFails), "FAKE_HELM_SECRETS=" + tc.helmSecrets, "FAKE_NS_FAIL=" + flag(tc.nsFails),
				"FAKE_UNINSTALL_FAIL=" + flag(tc.uninstallFails)}
			out, err := cmd.CombinedOutput()
			if failed := err != nil; failed != tc.wantFail {
				t.Fatalf("cleanup failed=%v, want %v:\n%s", failed, tc.wantFail, out)
			}

			raw, err := os.ReadFile(log)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			calls := string(raw)
			if strings.Contains(calls, "unsafe conditional delete") || strings.Contains(calls, "kubectl delete namespace") ||
				strings.Contains(calls, "kubectl delete clusterrole") || strings.Contains(calls, "namespaces/ml-dynamic-host") {
				t.Fatalf("unguarded or unowned delete:\n%s", calls)
			}
			if got := strings.Count(calls, "kubectl delete --raw /apis/rbac.authorization.k8s.io/v1/clusterrole"); got != tc.wantRBACDeletes {
				t.Errorf("got %d RBAC deletions, want %d:\n%s", got, tc.wantRBACDeletes, calls)
			}
			for _, want := range tc.wantCalls {
				if !strings.Contains(calls, want) {
					t.Errorf("expected call %q:\n%s", want, calls)
				}
			}
			for _, forbidden := range tc.forbidCalls {
				if strings.Contains(calls, forbidden) {
					t.Errorf("unexpected call %q:\n%s", forbidden, calls)
				}
			}
		})
	}
}
