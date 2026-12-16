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

// A local Docker image cannot satisfy a remote cluster. Check both the registry
// preflight and the Deployment readback without using a real Docker or kubectl.
func TestEKSUpgradeImage(t *testing.T) {
	if os.Getenv("FAKE_EKS_UPGRADE_CHILD") == "true" {
		r := newUpgradeRunner(t)
		r.verifyTargetImageAvailable()
		r.assertEKSCandidate("upgrade-test")
		return
	}
	const image = "test.invalid/operator:ci-candidate"
	for _, tc := range []struct {
		name, manifest, deployed, failure string
	}{
		{"candidate", "0", image, ""},
		{"local only", "1", image, "requires a registry-accessible upgrade image"},
		{"wrong deployment", "0", "test.invalid/operator:old", "does not match candidate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			for name, script := range map[string]string{
				"docker": `#!/bin/sh
if [ "$1 $2" = "manifest inspect" ]; then exit "$MANIFEST_STATUS"; fi
exit 0
`,
				"kubectl": `#!/bin/sh
[ "$1 $2 $3" = "get deployment marklogic-operator-controller-manager" ] || exit 1
echo 'Warning: test client warning' >&2
printf '%s' "$DEPLOYED"
`,
			} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestEKSUpgradeImage$")
			cmd.Env = append(os.Environ(), "PATH="+bin, "FAKE_EKS_UPGRADE_CHILD=true", "E2E_RUNTIME=eks",
				"E2E_UPGRADE_TARGET_IMAGE="+image, "MANIFEST_STATUS="+tc.manifest, "DEPLOYED="+tc.deployed)
			out, err := cmd.CombinedOutput()
			if (err != nil) != (tc.failure != "") || !strings.Contains(string(out), tc.failure) {
				t.Fatalf("unexpected result: %v\n%s", err, out)
			}
		})
	}
}
