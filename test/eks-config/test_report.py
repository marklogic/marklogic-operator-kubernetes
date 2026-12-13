# Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.
"""Offline checks for missing, skipped and mismatched EKS suite results."""

import io
import unittest
from pathlib import Path

import check_report as report


class ReportTest(unittest.TestCase):
    def test_required_cases_exist_and_match(self):
        root = Path(__file__).resolve().parents[1]
        for suite, name in report.REQUIRED.items():
            package = root if suite.startswith("upgrade-") else root / (
                "e2e-helm" if suite.startswith("namespace") else "e2e")
            with self.subTest(suite=suite):
                self.assertTrue(any(f"func {name}(" in path.read_text(encoding="utf-8")
                                    for path in package.glob("*_test.go")))
                for case in (name, name + "/workload"):
                    report.check(suite, io.StringIO(
                        f'<testsuites><testsuite><testcase name="{case}"/></testsuite></testsuites>'))

    def test_missing_wrong_or_unsuccessful(self):
        for case in ["", '<testcase name="TestUpgradeClusterScope"/>'] + [
            f'<testcase name="TestUpgradeNamespaceScope"><{tag}/></testcase>'
            for tag in ("skipped", "failure", "error")
        ]:
            with self.subTest(case=case), self.assertRaises(RuntimeError):
                report.check("upgrade-namespace", io.StringIO(f"<testsuite>{case}</testsuite>"))
