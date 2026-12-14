# Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.
"""Offline checks for missing, skipped and mismatched Go suite results."""

import io
import json
import os
import re
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import check_report as report


def passing_cases(suite):
    cases = []
    for parent, assessments in report.required_checks(suite):
        cases.append(parent)
        if not suite.startswith("upgrade-"):
            cases.append(parent + "/feature/unrelated")
            cases.extend(parent + "/feature/" + item for item in assessments)
    return cases


def junit(names, skipped=()):
    cases = "".join('<testcase name="{}">{}</testcase>'.format(
        name, "<skipped/>" if name in skipped else "") for name in names)
    return "<testsuite>" + cases + "</testsuite>"


class ReportTest(unittest.TestCase):
    def test_required_cases_exist_and_match(self):
        root = Path(__file__).resolve().parents[1]
        for suite, names in report.REQUIRED.items():
            package = root if suite.startswith("upgrade-") else root / (
                "e2e-helm" if suite.startswith("namespace") else "e2e")
            with self.subTest(suite=suite):
                for name, _ in report.required_checks(suite):
                    self.assertTrue(any(f"func {name}(" in path.read_text(encoding="utf-8")
                                        for path in package.glob("*_test.go")))
                cases = passing_cases(suite)
                if not suite.startswith("upgrade-"):
                    with self.assertRaises(RuntimeError):
                        report.check(suite, io.StringIO(junit(names)))
                report.check(suite, io.StringIO(junit(cases)))
                for name in cases:
                    if name.endswith("/unrelated"):
                        continue
                    with self.assertRaises(RuntimeError):
                        report.check(suite, io.StringIO(junit([item for item in cases if item != name])))
                    with self.assertRaises(RuntimeError):
                        report.check(suite, io.StringIO(junit(cases, [name])))

    @mock.patch.dict(os.environ, {"E2E_RUNTIME": "eks", "E2E_MARKLOGIC_IMAGE_VERSION": "db:latest-12",
                                  "E2E_REQUIRE_OBJECT_STORAGE_FIXTURE": "true"}, clear=True)
    def test_assessments_still_exist_in_the_go_suites(self):
        # The synthetic JUnit cases above cannot detect a renamed Go assessment.
        root = Path(__file__).resolve().parents[1]
        for scope in ("cluster", "namespace"):
            package = root / ("e2e" if scope == "cluster" else "e2e-helm")
            files = (list(package.glob("*_test.go")) + list((root / "objectstorage").glob("*.go")) +
                     [root / "utils" / "vac.go"])
            names = {name.replace(" ", "_") for path in files
                     for name in re.findall(r'"([^"\n]+)"', path.read_text(encoding="utf-8"))}
            for suite in report.REQUIRED:
                if suite.startswith("namespace") != (scope == "namespace") or suite.startswith("upgrade-"):
                    continue
                for parent, checks in report.required_checks(suite):
                    for check in checks:
                        for part in check.split("/"):
                            with self.subTest(suite=suite, parent=parent, check=part):
                                self.assertIn(part, names, "Go test name changed: " + part)

    @mock.patch.dict(os.environ, {"E2E_REQUIRE_OBJECT_STORAGE_FIXTURE": "true"}, clear=True)
    def test_required_token_clearing_covers_both_variants(self):
        for suite in ("cluster", "namespace"):
            names = passing_cases(suite)
            for variant in ("absent_key", "empty_value"):
                child = next(case for case in names if case.endswith("/OS-T02_session_token_clearing/" + variant))
                with self.assertRaisesRegex(RuntimeError, variant):
                    report.check(suite, io.StringIO(junit(names, [child])))

    def test_vac_requires_both_assessments_in_each_scope(self):
        for suite in ("vac", "namespace-vac"):
            parent = report.REQUIRED[suite][0]
            names = [parent, parent + "/VAC_core:_initial-provisioning/initial-provisioning",
                     parent + "/VAC_core:_primary-live-change/primary-live-change"]
            report.check(suite, io.StringIO(junit(names)))
            for name in names[1:]:
                with self.subTest(suite=suite, skipped=name), self.assertRaisesRegex(
                        RuntimeError, name.split("/")[-1]):
                    report.check(suite, io.StringIO(junit(names, [name])))

    @mock.patch.dict(os.environ, {}, clear=True)
    def test_diagnostics_and_required_storage_coverage(self):
        for suite, scope in (("cluster", "Cluster"), ("namespace", "Namespace")):
            resize = "TestVolumeResize" + scope + "Scoped"
            check = "PVCs_resized_to_target_size_in_both_" + ("watched_" if suite == "namespace" else "") + "namespaces"
            feature = resize + "/Volume_Resize_—_" + scope + "-Scoped,_Multi-Namespace"
            lifecycle = ("TestObjectStorage" + scope + "Scoped/Object_Storage_Credentials_—_" +
                         scope + "-Scoped/Credential_resolution_and_lifecycle/credential_lifecycle")
            diagnostic = passing_cases(suite) + [resize, feature, lifecycle]
            report.check(suite, io.StringIO(junit(diagnostic, [feature, lifecycle])))
            for env in ({"E2E_RUNTIME": "eks"}, {"E2E_REQUIRE_VOLUME_RESIZE": "true"}):
                with mock.patch.dict(os.environ, env), self.subTest(env=env, suite=suite):
                    with self.assertRaisesRegex(RuntimeError, check):
                        report.check(suite, io.StringIO(junit(diagnostic, [feature, lifecycle])))
                    report.check(suite, io.StringIO(junit(diagnostic + [feature + "/" + check], [lifecycle])))
            for env in ({"E2E_REQUIRE_OBJECT_STORAGE_FIXTURE": "true"}, {"E2E_OBJECT_STORAGE_FIXTURE": "/test"}):
                with mock.patch.dict(os.environ, env), self.subTest(env=env, suite=suite):
                    with self.assertRaisesRegex(RuntimeError, "credential_lifecycle"):
                        report.check(suite, io.StringIO(junit(diagnostic, [lifecycle])))
                    real = passing_cases(suite)
                    report.check(suite, io.StringIO(junit(real)))
                    rotation = next(case for case in real if case.endswith("/OS-T03_independent_rotation"))
                    with self.assertRaisesRegex(RuntimeError, "independent_rotation"):
                        report.check(suite, io.StringIO(junit(real, [rotation])))

    @mock.patch.dict(os.environ, {"E2E_MARKLOGIC_IMAGE_VERSION": "db:latest-11"}, clear=True)
    def test_full_suite_dynamic_checks_follow_marklogic_version(self):
        names = passing_cases("cluster")
        report.check("cluster", io.StringIO(junit(names)))
        for tag in ("latest-12", "12.0.3-ubi9-rootless-2.2.6"):
            with mock.patch.dict(os.environ, E2E_MARKLOGIC_IMAGE_VERSION="registry:5000/ml:" + tag):
                with self.assertRaisesRegex(RuntimeError, "TestDynamicHost"):
                    report.check("cluster", io.StringIO(junit(names)))
                report.check("cluster", io.StringIO(junit(passing_cases("cluster"))))

    def test_skipped_parent_or_all_skipped_cannot_satisfy_a_suite(self):
        parent = '<testcase name="TestMarklogicCluster"><skipped/></testcase>'
        child = '<testcase name="TestMarklogicCluster/workload"/>'
        with self.assertRaises(RuntimeError):
            report.check("cluster", io.StringIO(f"<testsuite>{parent}{child}</testsuite>"))
        with self.assertRaises(RuntimeError):
            report.check(None, io.StringIO(f"<testsuite>{parent}</testsuite>"))

    def test_missing_wrong_or_unsuccessful(self):
        for case in ["", '<testcase name="TestUpgradeClusterScope"/>'] + [
            f'<testcase name="TestUpgradeNamespaceScope"><{tag}/></testcase>'
            for tag in ("skipped", "failure", "error")
        ]:
            with self.subTest(case=case), self.assertRaises(RuntimeError):
                report.check("upgrade-namespace", io.StringIO(f"<testsuite>{case}</testsuite>"))

    def test_passing_representative_does_not_hide_other_failures(self):
        good = ('<testcase name="TestMarklogicCluster"/>'
                '<testcase name="TestMarklogicCluster/feature/check"/>')
        for bad in ['<testcase name="TestTLS"><failure message="unknown"/></testcase>',
                    '<testcase name="TestTLS"><error/></testcase>', good]:
            with self.subTest(bad=bad), self.assertRaises(RuntimeError):
                report.check("cluster", io.StringIO(f"<testsuite>{good}{bad}</testsuite>"))
        for attr in ['errors="1"', 'failures="4"', 'tests="3"', 'skipped="1"']:
            with self.subTest(attr=attr), self.assertRaises(RuntimeError):
                report.check("cluster", io.StringIO(f"<testsuites {attr}><testsuite>{good}</testsuite></testsuites>"))


def stream(*events):
    return io.StringIO("".join(json.dumps(dict(Package=pkg, Test=name, Action=action)) + "\n"
                               for pkg, name, action in events))


class EventTest(unittest.TestCase):
    start = ("p", "", "start")
    run_test = ("p", "TestTLS", "run")
    passed = ("p", "TestTLS", "pass")
    end = ("p", "", "pass")

    def test_parallel_packages_nested_tests_and_skips(self):
        events = report.read_events(stream(
            self.start, ("q", "", "start"), ("empty", "", "start"),
            self.run_test, ("p", "TestTLS", "pause"), ("empty", "", "skip"),
            ("q", "TestTLS", "run"), ("p", "TestTLS", "cont"), ("p", "TestTLS/a", "run"),
            ("p", "TestTLS/a", "output"), ("q", "TestTLS", "skip"), ("q", "", "pass"),
            ("p", "TestTLS/a", "pass"), self.passed, self.end))
        xml = """<testsuites tests="3">
          <testsuite tests="2"><testcase classname="p" name="TestTLS"/>
            <testcase classname="p" name="TestTLS/a"/></testsuite>
          <testsuite tests="1"><testcase classname="q" name="TestTLS"><skipped/></testcase></testsuite>
          <testsuite tests="0"/></testsuites>"""
        report.check(None, io.StringIO(xml), events)
        for wrong in [xml.replace("TestTLS/a", "TestTLS/b"), xml.replace("<skipped/>", ""),
                      xml.replace('classname="q"', 'classname="x"')]:
            with self.assertRaises(RuntimeError):
                report.check(None, io.StringIO(wrong), events)

    def test_incomplete_and_inconsistent_streams(self):
        # Even a passing parent and a matching XML file cannot account for
        # a subtest which started but lost its terminal event.
        for events in [[], [self.start, self.end], [self.start, self.run_test, self.passed],
                       [self.start, self.run_test, self.end],
                       [self.start, self.run_test, ("p", "TestTLS/child", "run"), self.passed, self.end],
                       [self.start, self.run_test, self.passed, self.passed, self.end],
                       [self.start, self.run_test, ("p", "TestTLS", "fail"), self.end],
                       [self.start, self.run_test, self.passed, ("p", "", "skip")],
                       [self.start, self.run_test, self.passed, self.end, self.start, self.end],
                       [self.start, self.run_test, self.passed, ("p", "", "fail")]]:
            with self.subTest(events=events), self.assertRaises(RuntimeError):
                report.read_events(stream(*events))
        with self.assertRaises(ValueError):
            report.read_events(io.StringIO('{"Action":'))


class RunnerTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.xml = Path(tmp.name).resolve() / "ci.xml"
        self.child = self.xml.with_name("ci-workloads.xml")
        self.args = ["-count=1", "-parallel", "4", "./test", "-run", "^TestUpgradeClusterScope$"]

    def fake_run(self, args, env):
        self.assertEqual(args[:3], ["gotestsum", "--format", "standard-verbose"])
        self.assertEqual(args[args.index("--") + 1:], self.args)
        xml = Path(args[args.index("--junitfile") + 1])
        json_path = Path(args[args.index("--jsonfile") + 1])
        xml.write_text('<testsuite><testcase classname="p" name="TestUpgradeClusterScope"/></testsuite>')
        name = "TestUpgradeClusterScope"
        json_path.write_text(stream(("p", "", "start"), ("p", name, "run"),
                                    ("p", name, "pass"), ("p", "", "pass")).read())
        return 0

    def test_successful_upgrade_archives_both_xml_files_only(self):
        def upgrade(args, env):
            child = Path(env[report.CHILD_REPORT])
            self.assertTrue(child.is_absolute())
            child.write_text(junit(passing_cases("cluster")))
            return self.fake_run(args, env)

        with mock.patch.object(report.subprocess, "call", upgrade):
            self.assertEqual(report.main(["run", "--suite", "upgrade-cluster", "--junitfile",
                                          str(self.xml), "--"] + self.args), 0)
        self.assertEqual(set(self.xml.parent.iterdir()), {self.xml, self.child})

    @mock.patch.dict(os.environ, E2E_RUNTIME="eks")
    def test_upgrade_workloads_cannot_skip_resize(self):
        def upgrade(args, env):
            names = passing_cases("cluster")
            resize = next(case for case in names if "PVCs_resized" in case)
            Path(env[report.CHILD_REPORT]).write_text(junit(names, [resize]))
            return self.fake_run(args, env)

        with mock.patch.object(report.subprocess, "call", upgrade), self.assertRaisesRegex(
                RuntimeError, "PVCs_resized"):
            report.run("upgrade-cluster", self.xml, self.args)

    def test_missing_upgrade_suite_cannot_reuse_old_xml(self):
        self.child.write_text('<testsuite><testcase name="TestMarklogicCluster"/>'
                              '<testcase name="TestMarklogicCluster/feature/check"/></testsuite>')
        with mock.patch.object(report.subprocess, "call", self.fake_run), self.assertRaises(FileNotFoundError):
            report.run("upgrade-cluster", self.xml, self.args)

    def test_failing_command_keeps_status_and_junit(self):
        def failure(args, env):
            self.assertNotIn(report.CHILD_REPORT, env)
            self.fake_run(args, env)
            return 7

        with mock.patch.dict(os.environ, {report.CHILD_REPORT: "old"}), mock.patch.object(
                report.subprocess, "call", failure):
            self.assertEqual(report.run(None, self.xml, self.args), 7)
        self.assertEqual(list(self.xml.parent.iterdir()), [self.xml])

    def test_zero_exit_with_unfinished_tests_still_fails_and_keeps_xml(self):
        def incomplete(args, env):
            self.fake_run(args, env)
            events = Path(args[args.index("--jsonfile") + 1])
            self.events = events
            lines = events.read_text().splitlines(True)
            with events.open("w") as output:
                output.writelines(lines[:-1])
                for name in ("TestTLS", "TestTLS/setup", "TestTLS/check", "TestTLS/teardown"):
                    output.write(stream(("p", name, "run")).read())
                output.write(lines[-1])
            return 0

        with mock.patch.object(report.subprocess, "call", incomplete), self.assertRaisesRegex(
                RuntimeError, "4 open tests"):
            report.run(None, self.xml, self.args)
        self.assertFalse(self.events.exists())
        self.assertTrue(self.xml.is_file())
