//go:build upgradee2e

// Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.

package upgradee2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Run the actual suite launcher with fake tools. A child process exposes the
// parent's test2json stream without sending any commands to a real cluster.
func TestReusedSuiteOutput(t *testing.T) {
	if scope := os.Getenv("FAKE_UPGRADE_SUITE_SCOPE"); scope != "" {
		r := &upgradeRunner{
			testingT:              t,
			repoRoot:              os.Getenv("FAKE_REPO_ROOT"),
			clusterSuiteTimeout:   "41m",
			namespaceSuiteTimeout: "52m",
		}
		if scope == "cluster" {
			r.runClusterE2ESuite()
		} else {
			r.runNamespaceE2ESuite("a,b")
		}
		return
	}

	const fakeTool = `#!/bin/sh
set -eu
tool=${0##*/}
[ -x "./$tool" ] && [ "$E2E_USE_EXISTING_OPERATOR" = true ] || exit 31
if [ "$FAKE_UPGRADE_SUITE_SCOPE" = namespace ]; then
    [ "$E2E_WATCHED_NAMESPACES" = a,b ] || exit 32
fi
printf '%s\n' "$tool" "$@" > args
printf '=== RUN   TestNested\n'
printf '%s\n' '--- PASS: TestNested (0.00s)' >&2
printf 'partial output'
exit "$FAKE_EXIT"
`
	const report = "reports/child suite.xml"
	for _, tc := range []struct {
		name, scope, tool, report, exit, want, failure string
	}{
		{"local cluster", "cluster", "go", "", "0",
			"go|test|-count=1|-timeout|41m|-v|-parallel|3|./test/e2e", ""},
		{"local namespace", "namespace", "go", "", "0",
			"go|test|-count=1|-timeout|52m|-v|-parallel|3|./test/e2e-helm", ""},
		{"cluster report", "cluster", "python3", report, "0",
			"python3|-B|test/eks-config/check_report.py|run|--suite|cluster|--junitfile|" + report + "|--|-count=1|-timeout|41m|-parallel|3|./test/e2e", ""},
		{"namespace report", "namespace", "python3", report, "0",
			"python3|-B|test/eks-config/check_report.py|run|--suite|namespace|--junitfile|" + report + "|--|-count=1|-timeout|52m|-parallel|3|./test/e2e-helm", ""},
		{"missing python", "cluster", "go", report, "0", "", "command failed: python3"},
		{"blank report path", "cluster", "go", " ", "0", "", "must be a non-empty path"},
		{"failed child", "namespace", "python3", report, "7", "", "exit status 7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, tc.tool), []byte(fakeTool), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestReusedSuiteOutput$", "-test.v=test2json")
			cmd.Env = []string{"PATH=" + bin, "FAKE_REPO_ROOT=" + bin, "FAKE_UPGRADE_SUITE_SCOPE=" + tc.scope,
				"FAKE_EXIT=" + tc.exit, "E2E_TOP_LEVEL_PARALLELISM=3"}
			if tc.report != "" {
				cmd.Env = append(cmd.Env, "E2E_UPGRADE_SUITE_REPORT="+tc.report)
			}
			raw, err := cmd.CombinedOutput()
			out := string(raw)
			if (err != nil) != (tc.failure != "") || !strings.Contains(out, tc.failure) {
				t.Fatalf("unexpected result: %v\n%s", err, out)
			}
			if tc.failure == "" || tc.exit != "0" {
				for _, line := range []string{"=== RUN   TestNested", "--- PASS: TestNested (0.00s)", "partial output"} {
					if strings.Count(out, line) != 1 || !strings.Contains(out, "\n    "+line+"\n") {
						t.Fatalf("nested output %q escaped or duplicated in the parent test:\n%s", line, out)
					}
				}
			}
			if tc.failure != "" {
				return
			}
			args, err := os.ReadFile(filepath.Join(bin, "args"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.ReplaceAll(strings.TrimSuffix(string(args), "\n"), "\n", "|"); got != tc.want {
				t.Fatalf("unexpected command %q, want %q", got, tc.want)
			}
		})
	}
}
