#!/usr/bin/env python3
# Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.
"""Require a passing, scope-specific test in each successful EKS gotestsum report."""

import sys
import xml.etree.ElementTree as ET

REQUIRED = {
    "cluster": "TestMarklogicCluster",
    "namespace": "TestMarklogicClusterNamespaceScoped",
    "istio": "TestIstioAmbientProvisioning",
    "vac": "TestVolumeAttributesClassClusterScoped",
    "namespace-vac": "TestVolumeAttributesClassNamespaceScoped",
    "upgrade-cluster": "TestUpgradeClusterScope",
    "upgrade-namespace": "TestUpgradeNamespaceScope",
}


def check(suite, report):
    required = REQUIRED[suite]
    for case in ET.parse(report).iter("testcase"):
        # gotestsum can emit both parent tests and their slash-separated subtests.
        if case.get("name", "").split("/", 1)[0] != required:
            continue
        if all(case.find(tag) is None for tag in ("skipped", "failure", "error")):
            return
    raise RuntimeError(f"EKS {suite} report has no passing {required} test")


if __name__ == "__main__":
    check(*sys.argv[1:])
