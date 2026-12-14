# Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.
"""Exercise Minikube upgrade image selection with local stand-ins only."""

from pathlib import Path
import subprocess
import tempfile
import unittest


CANDIDATE = "marklogic-kubernetes-operator:1.4.0-candidate"
FALLBACK = "marklogic-operator-kubernetes:e2e-local"
TARGETS = {
    "e2e-test-upgrade-cluster": ("e2e-cluster", "TestUpgradeClusterScope"),
    "e2e-test-upgrade-helm-namespace": ("e2e-namespace", "TestUpgradeNamespaceScope"),
}


class UpgradeImageTest(unittest.TestCase):
    def run_recipe(self, target, strict=True, failure="", candidate=CANDIDATE):
        makefile = Path(__file__).resolve().parents[2] / "Makefile"
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            calls = root / "calls"
            calls.touch()
            for name, script in {
                "go": "exit 0",  # Makefile queries go env while parsing.
                "minikube": """
                    echo "minikube $*" >> calls
                    case "$3" in
                        status) [ "$FAILURE" != status ] ;;
                        image) [ "$4" = load ] && [ "$FAILURE" != load ] ;;
                        *) exit 2 ;;
                    esac
                """,
                "docker": """
                    echo "docker $*" >> calls
                    [ "$1 $2" = "image inspect" ] || exit 2
                    [ "$FAILURE" != missing ] || [ "$3" = "$FALLBACK" ]
                """,
                "runner": 'echo "runner $E2E_UPGRADE_TARGET_IMAGE $*" >> calls',
            }.items():
                tool = root / name
                tool.write_text("#!/bin/sh\nset -eu\n" + script)
                tool.chmod(0o700)
            env = {"PATH": tmp + ":/usr/bin:/bin", "AWS_ACCOUNT_ID": "offline",
                   "FAILURE": failure, "FALLBACK": FALLBACK}
            if strict:
                env["E2E_REQUIRE_UPGRADE_TARGET_IMAGE"] = "true"
            args = ["make", "-f", str(makefile), target, "GO_TEST=runner",
                    "IMG=marklogic-kubernetes-operator:1.4.0", "MINIKUBE_PROFILE=" + TARGETS[target][0]]
            if candidate is not None:
                args.append("E2E_UPGRADE_TARGET_IMAGE=" + candidate)
            result = subprocess.run(args, cwd=tmp, env=env, stdout=subprocess.PIPE,
                                    stderr=subprocess.STDOUT, universal_newlines=True, timeout=15)
            return result, calls.read_text()

    def test_ci_requires_the_requested_image_before_either_suite_runs(self):
        for target in TARGETS:
            for failure, candidate in (("missing", CANDIDATE), ("status", CANDIDATE), ("load", CANDIDATE),
                                       ("", None), ("", "")):
                with self.subTest(target=target, failure=failure, candidate=candidate):
                    result, calls = self.run_recipe(target, failure=failure, candidate=candidate)
                    self.assertNotEqual(result.returncode, 0, result.stdout)
                    self.assertNotIn("runner ", calls)
                    self.assertNotIn(FALLBACK, calls)

    def test_ci_loads_candidate_and_local_diagnostics_can_fall_back(self):
        for target, (profile, case) in TARGETS.items():
            for strict, failure, expected in ((True, "", CANDIDATE), (False, "missing", FALLBACK)):
                with self.subTest(target=target, strict=strict):
                    result, calls = self.run_recipe(target, strict, failure)
                    self.assertEqual(result.returncode, 0, result.stdout)
                    self.assertIn("docker image inspect " + CANDIDATE, calls)
                    flags = "--overwrite=true " if strict else ""
                    self.assertIn("minikube -p {} image load {}{}".format(profile, flags, expected), calls)
                    self.assertIn("runner " + expected + " ", calls)
                    self.assertIn("-run ^{}$".format(case), calls)
