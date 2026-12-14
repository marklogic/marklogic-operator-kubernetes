#!/usr/bin/env python3
# Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.
"""Run gotestsum and reconcile Go test events with the archived JUnit results."""

import argparse
import json
import os
from pathlib import Path
import re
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
    "cluster": ("TestMarklogicCluster", "TestObjectStorageClusterScoped"),
    "namespace": ("TestMarklogicClusterNamespaceScoped", "TestObjectStorageNamespaceScoped"),
    "istio": ("TestIstioAmbientProvisioning", "TestIstioAmbientResilience",
              "TestIstioAmbientNetworkGatekeeper", "TestNonIstioRegression"),
    "vac": ("TestVolumeAttributesClassClusterScoped",),
    "namespace-vac": ("TestVolumeAttributesClassNamespaceScoped",),
    "upgrade-cluster": ("TestUpgradeClusterScope",),
    "upgrade-namespace": ("TestUpgradeNamespaceScope",),
}
CHILD_REPORT = "E2E_UPGRADE_SUITE_REPORT"

# Names below are relative to Test/feature/. Check the actual assessment,
# since a skipped setup or nested check may leave a passing parent in JUnit.
VAC = ("initial-provisioning", "primary-live-change")
RESIZE = {
    "cluster": "TestVolumeResizeClusterScoped",
    "namespace": "TestVolumeResizeNamespaceScoped",
}
ASSESSMENTS = {
    "TestMarklogicCluster": ("MarklogicCluster_Pod_created",),
    "TestMarklogicClusterNamespaceScoped": ("MarklogicCluster_pod_running",),
    RESIZE["cluster"]: ("PVCs_resized_to_target_size_in_both_namespaces",),
    RESIZE["namespace"]: ("PVCs_resized_to_target_size_in_both_watched_namespaces",),
    "TestVolumeAttributesClassClusterScoped": VAC,
    "TestVolumeAttributesClassNamespaceScoped": VAC,
    "TestIstioAmbientProvisioning": ("MarkLogic_cluster_is_formed",),
    "TestIstioAmbientResilience": ("Process_crash_triggers_container_restart",
                                   "Pod_recovers_and_cluster_is_healthy"),
    "TestIstioAmbientNetworkGatekeeper": ("Inter-node_communication_works_via_mesh",),
    "TestNonIstioRegression": ("Cluster_forms_normally_without_Istio",),
    "TestDynamicHostLifecycleClusterScoped": ("Scale-to-zero_cleans_up_all_dynamic_hosts",),
}
for parent in REQUIRED["dynamic-drain"]:
    ASSESSMENTS[parent] = ("Busy_requests_and_queued_tasks_drain_before_exact_pod_retirement",
                           "Timeout_stays_blocked_until_an_explicit_one-use_retry",
                           "Pre-commit_cancellation_restores_the_original_healthy_host")
for parent in REQUIRED["dynamic-hpa"]:
    ASSESSMENTS[parent] = ("HPA_scale_changes_preserve_parent_seed_and_graceful_busy_retirement",)


def required_checks(suite):
    parents = REQUIRED[suite]
    if suite in ("cluster", "namespace"):
        # The two packages share test names but use different assessment names.
        cluster = suite == "cluster"
        yield "TestTlsWithNamedCert", ("Verify_Named_Certificate" if cluster else "Named_certificates_are_applied",)
        yield "TestTlsWithMultiNode", ("Verify_Named_Cert_on_Multi_Node" if cluster else
                                       "Named_certs_applied_on_multi-node_cluster",)
        yield "TestLogCollectionDisabled", ("Fluent-bit_ConfigMap_not_created",
                                            "Pod_created_without_fluent-bit" if cluster else
                                            "Pod_created_without_fluent-bit_container")
    if suite in RESIZE and (os.getenv("E2E_RUNTIME") == "eks" or
                            os.getenv("E2E_REQUIRE_VOLUME_RESIZE", "").lower() == "true"):
        parents += (RESIZE[suite],)
    if suite == "cluster":
        # Match the supported tags in skipIfDynamicHostUnsupported. Full ML11
        # suites legitimately skip dynamic hosts, but ML12 release runs must not.
        image = os.getenv("E2E_MARKLOGIC_IMAGE_VERSION", "").split("@")[0]
        major = re.fullmatch(r"(?:v?(\d+)(?:[.\-].*)?|latest-(\d+))", image.split(":")[-1])
        if major and int(major.group(1) or major.group(2)) >= 12:
            parents += REQUIRED["dynamic-host"] + REQUIRED["dynamic-drain"] + REQUIRED["dynamic-hpa"]
    for parent in parents:
        if parent.startswith("TestObjectStorage"):
            prefix = "Credential_resolution_and_lifecycle/"
            checks = ("OS-T05_cross_namespace_secret_does_not_resolve",
                      "OS-T05_missing_secret_and_revision_watch", "OS-T11_scale_while_credentials_invalid",
                      "OS-T14_sanitized_status_events_and_operator_logs")
            if (os.getenv("E2E_REQUIRE_OBJECT_STORAGE_FIXTURE", "").lower() == "true" or
                    os.getenv("E2E_OBJECT_STORAGE_FIXTURE", "").strip()):
                checks += ("credential_lifecycle", "credential_lifecycle/OS-T03_independent_rotation",
                           "credential_lifecycle/OS-T07_detach_and_identical_recreation",
                           "credential_lifecycle/OS-T12_remove_providers")
            if os.getenv("E2E_REQUIRE_OBJECT_STORAGE_FIXTURE", "").lower() == "true":
                checks += ("credential_lifecycle/OS-T02_session_token_clearing/absent_key",
                           "credential_lifecycle/OS-T02_session_token_clearing/empty_value")
            yield parent, tuple(prefix + name for name in checks)
        else:
            yield parent, () if suite.startswith("upgrade-") else ASSESSMENTS[parent]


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
    for required, assessments in required_checks(suite):
        if required not in passed:
            raise RuntimeError(f"{suite} report has no passing {required} test")
        completed = {name.split("/", 2)[2] for name in passed
                     if name.startswith(required + "/") and name.count("/") >= 2}
        for assessment in assessments:
            if assessment not in completed:
                raise RuntimeError(f"{suite} report has no passing {required} assessment: {assessment}")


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
