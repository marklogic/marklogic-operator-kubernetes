#!/usr/bin/env python3
# Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.
"""Run gotestsum and reconcile Go test events with the archived JUnit results."""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import xml.etree.ElementTree as ET

REQUIRED = {
    "dynamic-host": ("TestDynamicHostLifecycleClusterScoped",),
    "dynamic-drain": ("TestDynamicDrainPVCClusterScoped", "TestDynamicDrainEmptyDirClusterScoped"),
    "dynamic-hpa": ("TestDynamicHPAPVCClusterScoped", "TestDynamicHPAEmptyDirClusterScoped"),
    "volume-resize": ("TestVolumeResizeClusterScoped",),
    "cluster": ("TestMarklogicCluster",),
    "namespace": ("TestMarklogicClusterNamespaceScoped",),
    "istio": ("TestIstioAmbientProvisioning",),
    "vac": ("TestVolumeAttributesClassClusterScoped",),
    "namespace-vac": ("TestVolumeAttributesClassNamespaceScoped",),
    "upgrade-cluster": ("TestUpgradeClusterScope",),
    "upgrade-namespace": ("TestUpgradeNamespaceScope",),
}
CHILD_REPORT = "E2E_UPGRADE_SUITE_REPORT"


def read_events(stream):
    # gotestsum can return zero and synthesize "unknown" failures (or omit
    # subtests) when a package passes with run events still outstanding.
    packages = set()
    finished = set()
    tested = set()
    pending = set()
    results = {}
    for number, line in enumerate(stream, 1):
        event = json.loads(line)
        if not isinstance(event, dict):
            raise RuntimeError(f"Malformed Go test event at line {number}")
        action = event.get("Action")
        package = event.get("Package")
        name = event.get("Test")
        if action in ("output", "build-output", "pause", "cont", "attr"):
            continue
        key = (package, name)
        if action == "start" and package and package not in packages and package not in finished:
            packages.add(package)
        elif action == "run" and name and package in packages and key not in results and key not in pending:
            tested.add(package)
            pending.add(key)
        elif action in ("pass", "skip") and package in packages:
            if not name:
                if action == "skip" and package in tested:
                    raise RuntimeError("Package with executed tests was marked skipped")
                packages.remove(package)
                finished.add(package)
            elif key in pending:
                pending.remove(key)
                results[key] = action
            else:
                raise RuntimeError(f"Unmatched test result at event {number}")
        else:
            raise RuntimeError(f"Failed or invalid Go test event at line {number}")
    if packages or pending or not results:
        raise RuntimeError(f"Incomplete Go test stream: {len(packages)} open packages, "
                           f"{len(pending)} open tests, {len(results)} results")
    return results


def check(suite, report, events=None):
    root = ET.parse(report).getroot()
    results = {}
    for section in root.iter():
        if section.tag in ("failure", "error"):
            raise RuntimeError("JUnit contains a failed or errored test")
        if section.tag in ("testsuites", "testsuite"):
            if any(int(section.get(attr, 0)) for attr in ("failures", "errors")):
                raise RuntimeError("JUnit reports failures or errors")
            for count, tag in (("tests", "testcase"), ("skipped", "skipped")):
                if count in section.attrib and int(section.get(count)) != sum(1 for _ in section.iter(tag)):
                    raise RuntimeError(f"Inconsistent JUnit {count} count")
        if section.tag == "testcase":
            key = (section.get("classname"), section.get("name"))
            if not key[1] or key in results:
                raise RuntimeError("Unnamed or duplicate JUnit test")
            results[key] = "skip" if section.find("skipped") is not None else "pass"
    if not results or (events is not None and results != events):
        raise RuntimeError("Missing or inconsistent JUnit results")
    passed = {name for (_, name), status in results.items() if status == "pass"}
    if not passed:
        raise RuntimeError("JUnit report contains only skipped tests")
    if not suite:
        return
    for required in REQUIRED[suite]:
        if required not in passed:
            raise RuntimeError(f"{suite} report has no passing {required} test")
        # e2e-framework may report a passing parent when setup skips its
        # feature. Require an assessment (Test/feature/assessment) as well.
        if not suite.startswith("upgrade-") and not any(
                name.startswith(required + "/") and name.count("/") >= 2 for name in passed):
            raise RuntimeError(f"{suite} report has no passing assessment for {required}")


def run(suite, report, go_args):
    target = Path(report).resolve()
    target.parent.mkdir(parents=True, exist_ok=True)
    env = os.environ.copy()
    env.pop(CHILD_REPORT, None)
    # Use new files for each invocation. Only JUnit leaves this private
    # directory. Raw JSON contains all test output and must not be archived.
    with tempfile.TemporaryDirectory() as temp:
        xml = Path(temp).resolve() / target.name
        events = Path(temp) / "events.json"
        reports = [xml]
        if suite and suite.startswith("upgrade-"):
            child = xml.with_name(xml.stem + "-workloads.xml")
            env[CHILD_REPORT] = str(child)
            reports.append(child)
        try:
            code = subprocess.call(["gotestsum", "--format", "standard-verbose",
                                    "--junitfile", str(xml), "--jsonfile", str(events), "--"] + go_args, env=env)
            if code:
                return code
            with events.open(encoding="utf-8") as stream:
                check(suite, str(xml), read_events(stream))
            if len(reports) > 1:
                # The nested runner validated its own Go events before returning.
                check(suite.split("-", 1)[1], str(child))
            return 0
        finally:
            for path in reports:
                if path.exists():
                    shutil.move(str(path), str(target.parent / path.name))


def main(argv):
    if argv and argv[0] == "run":
        parser = argparse.ArgumentParser()
        parser.add_argument("--suite", choices=REQUIRED)
        parser.add_argument("--junitfile", required=True)
        parser.add_argument("go_args", nargs=argparse.REMAINDER)
        args = parser.parse_args(argv[1:])
        if len(args.go_args) < 2 or args.go_args[0] != "--":
            parser.error("expected -- followed by go test arguments")
        return run(args.suite, args.junitfile, args.go_args[1:])
    check(*argv)


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except (RuntimeError, OSError, ValueError, ET.ParseError) as exc:
        sys.exit(f"Test report validation failed: {exc}")
