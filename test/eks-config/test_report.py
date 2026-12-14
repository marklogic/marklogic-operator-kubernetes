# Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.
"""Offline checks for missing, skipped and mismatched Go suite results."""

import io
import json
import os
import tempfile
import unittest
from pathlib import Path
from unittest import mock

import check_report as report


class ReportTest(unittest.TestCase):
    def test_required_cases_exist_and_match(self):
        root = Path(__file__).resolve().parents[1]
        for suite, names in report.REQUIRED.items():
            package = root if suite.startswith("upgrade-") else root / (
                "e2e-helm" if suite.startswith("namespace") else "e2e")
            with self.subTest(suite=suite):
                for name in names:
                    self.assertTrue(any(f"func {name}(" in path.read_text(encoding="utf-8")
                                        for path in package.glob("*_test.go")))
                cases = "".join(f'<testcase name="{name}"/>' for name in names)
                if not suite.startswith("upgrade-"):
                    with self.assertRaises(RuntimeError):
                        report.check(suite, io.StringIO(f"<testsuite>{cases}</testsuite>"))
                    cases += "".join(f'<testcase name="{name}/feature/assessment"/>' for name in names)
                report.check(suite, io.StringIO(f"<testsuites><testsuite>{cases}</testsuite></testsuites>"))
                for name in names:
                    partial = cases.replace(f'name="{name}"', f'name="{name}/workload"')
                    with self.assertRaises(RuntimeError):
                        report.check(suite, io.StringIO(f"<testsuite>{partial}</testsuite>"))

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
            child.write_text('<testsuite><testcase name="TestMarklogicCluster"/>'
                             '<testcase name="TestMarklogicCluster/feature/check"/></testsuite>')
            return self.fake_run(args, env)

        with mock.patch.object(report.subprocess, "call", upgrade):
            self.assertEqual(report.main(["run", "--suite", "upgrade-cluster", "--junitfile",
                                          str(self.xml), "--"] + self.args), 0)
        self.assertEqual(set(self.xml.parent.iterdir()), {self.xml, self.child})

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
