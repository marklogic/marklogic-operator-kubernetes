# Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.
"""Exercise the deploy recipe without a cluster or a generated manifest."""

import subprocess
import tempfile
import unittest
from pathlib import Path


class DeployTest(unittest.TestCase):
    def test_eks_checks_crds_before_creating_rbac(self):
        makefile = Path(__file__).resolve().parents[2] / "Makefile"
        check = "config/crd apply --server-side --dry-run=server -f - -o name"
        deploy = "config/default apply --server-side -f -"
        for runtime, failure, expected in [
            ("eks", "conflict", [check]),
            ("eks", "render", [check]),
            ("eks", "", [check, deploy]),
            ("", "", [deploy]),
        ]:
            with self.subTest(runtime=runtime, failure=failure), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                (root / "config/manager").mkdir(parents=True)
                for name, script in {
                    "go": "exit 0",  # Makefile queries go env while parsing.
                    "kustomize": """
                        [ "$1" = build ] || exit 0
                        echo "$2"
                        # Even a partially rendered stream must fail the pipeline.
                        if [ "$FAILURE" = render ] && [ "$2" = config/crd ]; then exit 1; fi
                    """,
                    "kubectl": """
                        read -r manifest
                        echo "$manifest $*" >> calls
                        if [ "$FAILURE" = conflict ] && [ "$manifest" = config/crd ]; then exit 1; fi
                    """,
                }.items():
                    tool = root / name
                    tool.write_text("#!/bin/sh\nset -eu\n" + script)
                    tool.chmod(0o700)
                result = subprocess.run(
                    ["make", "-f", str(makefile), "-o", "manifests", "-o", "kustomize", "deploy"],
                    cwd=tmp, env={"PATH": tmp + ":/usr/bin:/bin", "KUSTOMIZE": "kustomize",
                                  "E2E_RUNTIME": runtime, "FAILURE": failure, "AWS_ACCOUNT_ID": "offline"},
                    stdout=subprocess.PIPE, stderr=subprocess.STDOUT, universal_newlines=True, timeout=15)
                self.assertEqual((root / "calls").read_text().splitlines(), expected, result.stdout)
                self.assertEqual(result.returncode != 0, bool(failure), result.stdout)
