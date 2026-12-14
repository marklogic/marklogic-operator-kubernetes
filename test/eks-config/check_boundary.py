#!/usr/bin/env python3
# Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.
"""Read-only checks between operator installations on the dedicated Jenkins EKS cluster."""

import json
import re
import subprocess
import sys
import time

CRDS = ("marklogicclusters.marklogic.progress.com", "marklogicgroups.marklogic.progress.com")
# Use the same namespace policy for visible namespaces and orphaned fixtures.
FIXED = set("""
marklogic-operator-system ednode tls-self-signed marklogic-tlsnamed marklogic-tlsednode
haproxy-pathbased haproxy-test istio-ambient-test istio-resilience-test istio-multinode-test
non-istio-test loki grafana
""".split())
PREFIXES = ("ml-ns-", "mlop-upg-", "ml-upg-", "ml-dynamic-", "ml-resize-", "ml-vac",
            "ml-object-storage", "ml-cluster-test", "log-test")
TEST_NAMESPACE = re.compile("^(" + "|".join(
    [re.escape(name) + "$" for name in sorted(FIXED)] + [re.escape(p) for p in PREFIXES]) + ")")
RESOURCES = ("pods", "persistentvolumeclaims", "persistentvolumes", "configmaps", "serviceaccounts")
OPERATORS = ("marklogic-operator", "mlop-upg-")
MANAGER = "marklogic-operator-controller-manager"


def read(*args):
    # Jenkins still runs Python 3.6, before the text keyword was added.
    return subprocess.check_output(args, universal_newlines=True, timeout=45).strip()


def operator_deployments():
    # A namespace-scoped installation may use an arbitrary Helm release name.
    # A dormant manager can restart as soon as this build scales up workers.
    result = read("kubectl", "get", "deployments", "-A", "--field-selector=metadata.name=" + MANAGER,
                  "-o", "json")
    for deployment in json.loads(result)["items"]:
        metadata = deployment["metadata"]
        description = "deployment/{}/{}".format(metadata["namespace"], metadata["name"])
        annotations = metadata.get("annotations") or {}
        release = annotations.get("meta.helm.sh/release-name", "")
        # Only log a plausible Helm name, never arbitrary annotations or pod configuration.
        if re.fullmatch(r"[a-z0-9][a-z0-9.-]{0,52}", release):
            description += " (Helm release {})".format(release)
        yield description


def orphaned_fixtures(expected):
    # A forced namespace finalization can leave objects accessible by their old namespace.
    # Only accept a complete report. Keep client diagnostics and arbitrary object names out of CI.
    try:
        output = subprocess.check_output(("eks-test-inventory", expected, TEST_NAMESPACE.pattern),
                                         stderr=subprocess.DEVNULL, universal_newlines=True, timeout=45)
        counts = json.loads(output)
    except (OSError, subprocess.SubprocessError, ValueError):
        raise RuntimeError("Could not verify EKS test inventory") from None
    if (not isinstance(counts, dict) or counts.keys() != set(RESOURCES) or
            any(type(n) is not int or n < 0 for n in counts.values())):
        raise RuntimeError("Invalid EKS test inventory")
    return [f"{key}={counts[key]}" for key in RESOURCES if counts[key]]


def pending(expected):
    if read("kubectl", "config", "current-context") != expected:
        raise RuntimeError("Refusing to run on an unexpected Kubernetes context")
    leftovers = []
    for name in read("kubectl", "get", "namespaces", "-o", "name").split():
        ns = name.split("/")[-1]
        if TEST_NAMESPACE.match(ns):
            leftovers.append(name)
    # Helm 3 defaults to deployed/failed only. Helm 4 rejects --all.
    releases = read("helm", "list", "--all-namespaces", "--max", "0", "--deployed",
                    "--failed", "--pending", "--superseded", "--uninstalled", "--uninstalling", "-q")
    for name in releases.split():
        if name.startswith(OPERATORS):
            leftovers.append("release/" + name)
    for name in read("kubectl", "get", "clusterroles,clusterrolebindings", "-o", "name").split():
        if name.split("/")[-1].startswith(OPERATORS) or name in (
                "clusterrolebinding.rbac.authorization.k8s.io/metrics-reader-e2e-binding",
                "clusterrolebinding/metrics-reader-e2e-binding"):
            leftovers.append(name)
    leftovers.extend(operator_deployments())
    # Helm deliberately keeps these definitions. Empty CRDs may be adopted by the next release.
    for crd in CRDS:
        state = read("kubectl", "get", "crd", crd, "--ignore-not-found", "-o",
                     "jsonpath={.metadata.name}{.metadata.deletionTimestamp}")
        if state and (state != crd or read("kubectl", "get", crd, "-A", "-o", "name")):
            leftovers.append(crd)
    # Avoid cluster-wide inventory polling while ordinary teardown is visibly in progress.
    return leftovers or orphaned_fixtures(expected)


def worker_counts(region, cluster, nodegroup):
    desired = read("aws", "eks", "describe-nodegroup", "--region", region,
                   "--cluster-name", cluster, "--nodegroup-name", nodegroup,
                   "--query", "nodegroup.scalingConfig.desiredSize", "--output", "text")
    if not re.fullmatch("[0-9]+", desired):
        raise RuntimeError("Could not determine the EKS node group desired size")
    nodes = read("kubectl", "--request-timeout=15s", "get", "nodes", "-l",
                 f"eks.amazonaws.com/nodegroup={nodegroup}", "-o", "name")
    return int(desired), len(nodes.splitlines())


def wait_for_idle(region, cluster, nodegroup, timeout=1200):
    # A delayed API response counts against the wait. Log counts only, so
    # interrupted jobs still leave a useful snapshot without node names.
    deadline = time.monotonic() + timeout
    while True:
        desired, registered = worker_counts(region, cluster, nodegroup)
        print(f"EKS workers desired={desired} registered={registered}", flush=True)
        if (desired, registered) == (0, 0):
            print("Worker nodes deregistered")
            return
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise RuntimeError("Timed out waiting for EKS worker scale-down")
        time.sleep(min(15, remaining))


def require_idle(region, cluster, nodegroup):
    if worker_counts(region, cluster, nodegroup) != (0, 0):
        raise RuntimeError(f"Expected an idle EKS node group before setup: {nodegroup}")


def check(account, region, cluster, nodegroup=None):
    if not re.fullmatch(r"[0-9]{12}", account):
        raise ValueError("Missing or invalid EKS account")
    expected = f"arn:aws:eks:{region}:{account}:cluster/{cluster}"
    deadline = time.monotonic() + 300
    while True:
        items = pending(expected)
        if not items:
            if nodegroup is not None:
                require_idle(region, cluster, nodegroup)
            print("EKS operator boundary clean")
            return
        if time.monotonic() >= deadline:
            raise RuntimeError(f"Operator resources still present: {items}")
        print(f"Waiting for operator teardown: {items}", flush=True)
        time.sleep(10)


if __name__ == "__main__":
    if sys.argv[1:2] == ["--wait-idle"]:
        region, cluster, nodegroup = sys.argv[2:]
        wait_for_idle(region, cluster, nodegroup)
    else:
        check(*sys.argv[1:])
