# Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.
"""Offline tests. Only the optional Helm flag check invokes a CLI, with --help."""
import json
import shutil
import subprocess
import sys
import unittest
from unittest.mock import patch

import check_boundary as guard

EMPTY = dict.fromkeys(guard.RESOURCES, 0)


class BoundaryTest(unittest.TestCase):
    def test_helm_list_flags_and_failure(self):
        with patch.object(guard, "read", side_effect=[
                "expected", "", subprocess.CalledProcessError(1, "helm")]) as read:
            with self.assertRaises(subprocess.CalledProcessError):
                guard.pending("expected")
            args = read.call_args[0]
        self.assertEqual(args[:2], ("helm", "list"))
        self.assertNotIn("--all", args)
        self.assertTrue({"--all-namespaces", "--deployed", "--failed", "--pending",
                         "--superseded", "--uninstalled", "--uninstalling", "-q"} <= set(args))
        self.assertEqual(args[args.index("--max") + 1], "0")
        if shutil.which("helm"):
            # Cobra parses the actual flags before displaying help, without contacting Kubernetes.
            subprocess.check_call(args + ("--help",), stdout=subprocess.DEVNULL, timeout=15)

    def test_read_with_python36_subprocess_options(self):
        # Exercise the real subprocess path, limiting keywords to those available on Jenkins.
        check_output = subprocess.check_output

        def compatible_output(args, *, timeout, universal_newlines=False):
            self.assertEqual(timeout, 45)
            return check_output(args, timeout=timeout, universal_newlines=universal_newlines)

        with patch.object(guard.subprocess, "check_output", compatible_output):
            self.assertEqual(guard.read(sys.executable, "-c", "print('  expected  ')"), "expected")
            with self.assertRaises(subprocess.CalledProcessError):
                guard.read(sys.executable, "-c", "raise SystemExit(1)")

    def test_preflight_requires_idle_workers(self):
        with patch.object(guard, "pending", return_value=[]), patch.object(guard, "read") as read:
            for desired, nodes in [("4", ""), ("None", ""), ("0", "node/worker")]:
                with self.subTest(desired=desired, nodes=nodes), self.assertRaises(RuntimeError):
                    read.side_effect = [desired, nodes]
                    guard.check("123456789012", "us-west-1", "test", "ml-worker")
            read.side_effect = ["0", ""]
            guard.check("123456789012", "us-west-1", "test", "ml-worker")
            self.assertIn("eks.amazonaws.com/nodegroup=ml-worker", read.call_args[0])
            read.reset_mock()
            guard.check("123456789012", "us-west-1", "test")
            read.assert_not_called()

    def test_cleanup_confirms_both_counts_without_logging_names(self):
        results = ["2", "", "0", "node/private-a\nnode/private-b", "0", ""]
        with patch.object(guard, "read", side_effect=results), patch.object(guard.time, "sleep") as sleep, \
                patch("builtins.print") as output:
            guard.wait_for_idle("us-west-1", "test", "ml-worker")
            self.assertEqual(sleep.call_count, 2)
            self.assertIn("desired=0 registered=2", str(output.call_args_list))
            self.assertNotIn("private", str(output.call_args_list))

    def test_cleanup_rejects_timeout_unknown_size_and_query_failure(self):
        for values in (["1", ""], ["0", "node/a"], ["None"], ["0", subprocess.CalledProcessError(1, "kubectl")]):
            with patch.object(guard, "read", side_effect=values), self.subTest(values=values), \
                    self.assertRaises((RuntimeError, subprocess.CalledProcessError)):
                guard.wait_for_idle("us-west-1", "test", "ml-worker", timeout=0)

    def inspect(self, data):
        def fake(*args):
            if args[:3] == ("kubectl", "config", "current-context"):
                return "expected"
            if args[:3] == ("kubectl", "get", "crd"):
                return data.get("definition", args[3])
            if args[:3] == ("kubectl", "get", "deployments"):
                self.assertIn("--field-selector=metadata.name=marklogic-operator-controller-manager", args)
                self.assertIn("-A", args)
                return json.dumps({"items": data.get("deployments", [])})
            return data.get(args[2] if args[0] == "kubectl" else "helm", "")

        with patch.object(guard, "read", side_effect=fake), \
                patch.object(guard.subprocess, "check_output", return_value=json.dumps(EMPTY)) as probe:
            result = guard.pending("expected")
            if result:
                probe.assert_not_called()
            else:
                probe.assert_called_once()
            return result

    def test_inventory_uses_the_visible_namespace_rules(self):
        for name in list(guard.FIXED) + list(guard.PREFIXES) + [
                "ml-dynamic-drain-pvc", "ml-dynamic-drain-hpa-emptydir", "ml-ns-test",
                "mlop-upg-cluster-42", "ml-upg-ns-42", "ml-vac-unsupported", "log-test-secret-env",
                "default", "kube-system", "istio-system", "other-ml-dynamic-drain-pvc",
                "loki-backend", "ednode2", "ml-dynamic", "ml-ns"]:
            expected = name in guard.FIXED or name.startswith(guard.PREFIXES)
            self.assertEqual(bool(guard.TEST_NAMESPACE.match(name)), expected, name)
            self.assertEqual(bool(self.inspect({"namespaces": "namespace/" + name})), expected, name)

    def test_orphans_block_preflight_and_handoff_with_no_namespace_or_crd(self):
        expected = "arn:aws:eks:us-west-1:123456789012:cluster/test"
        clean = [expected, "namespace/kube-system", "", "", '{"items":[]}', "", ""]
        for nodegroup in ("ml-worker", None):
            for key in guard.RESOURCES:
                with self.subTest(key=key, nodegroup=nodegroup), patch.object(guard, "read", side_effect=clean), \
                        patch.object(guard.time, "monotonic", side_effect=[0, 301]), \
                        patch.object(guard.subprocess, "check_output", return_value=json.dumps(
                            dict(EMPTY, **{key: 1}))) as probe:
                    with self.assertRaisesRegex(RuntimeError, key + "=1"):
                        guard.check("123456789012", "us-west-1", "test", nodegroup)
                    probe.assert_called_once_with(("eks-test-inventory", expected, guard.TEST_NAMESPACE.pattern),
                                                  stderr=subprocess.DEVNULL, universal_newlines=True, timeout=45)

        residue = {"pods": 4, "persistentvolumeclaims": 1, "persistentvolumes": 1,
                   "configmaps": 6, "serviceaccounts": 2}
        with patch.object(guard, "read", side_effect=clean * 2 + ["0", ""]) as read, \
                patch.object(guard.subprocess, "check_output", side_effect=[json.dumps(residue), json.dumps(EMPTY)]), \
                patch.object(guard.time, "sleep") as sleep, patch("builtins.print") as output:
            guard.check("123456789012", "us-west-1", "test", "ml-worker")
            sleep.assert_called_once_with(10)
            for key, value in residue.items():
                self.assertIn(f"{key}={value}", str(output.call_args_list[0]))
            self.assertIn("nodes", read.call_args[0])
            self.assertIn("boundary clean", str(output.call_args_list[-1]))

    def test_inventory_errors_never_mean_clean_or_log_object_data(self):
        for value in ["", "private", "null", "[]", '{"pods":0}', json.dumps(dict(EMPTY, private=0)),
                      json.dumps(dict(EMPTY, pods=False)), json.dumps(dict(EMPTY, configmaps=-1)),
                      json.dumps(dict(EMPTY, persistentvolumes="0")), FileNotFoundError("private"),
                      subprocess.CalledProcessError(1, "private"), subprocess.TimeoutExpired("private", 45)]:
            with self.subTest(value=value), patch.object(guard.subprocess, "check_output", side_effect=[value]), \
                    self.assertRaisesRegex(RuntimeError, "EKS test inventory") as caught:
                guard.orphaned_fixtures("expected")
            self.assertNotIn("private", str(caught.exception))

    def test_empty_or_retained_definitions(self):
        self.assertEqual(self.inspect({"definition": ""}), [])
        self.assertEqual(self.inspect({"namespaces": "namespace/kube-system",
                                       "helm": "aws-load-balancer-controller"}), [])

    def test_only_the_exact_metrics_fixture_binding_blocks_handoff(self):
        key = "clusterroles,clusterrolebindings"
        name = "metrics-reader-e2e-binding"
        for kind in ("clusterrolebinding.rbac.authorization.k8s.io", "clusterrolebinding"):
            match = kind + "/" + name
            self.assertEqual(self.inspect({key: match}), [match])
            self.assertEqual(self.inspect({key: match + "-other\nclusterrole/" + name}), [])

    def test_leftovers(self):
        for key, value in [
            ("namespaces", "namespace/ml-ns-test"),
            ("namespaces", "namespace/mlop-upg-cluster-1234"),
            ("helm", "mlop-upg-ns-1234"),
            ("clusterroles,clusterrolebindings", "clusterrole/marklogic-operator-manager-role"),
            ("definition", "terminating"),
            (guard.CRDS[0], "marklogiccluster/example"),
            (guard.CRDS[1], "marklogicgroup/example"),
        ]:
            with self.subTest(key=key, value=value):
                self.assertTrue(self.inspect({key: value}))

    def test_dormant_operators_block_even_with_custom_release_names(self):
        manager = "marklogic-operator-controller-manager"
        deployments = [
            {"metadata": {"name": manager, "namespace": "demo-system",
                          "annotations": {"meta.helm.sh/release-name": "custom-demo",
                                          "other": "private"}}, "spec": {"replicas": 1}, "status": {}},
            {"metadata": {"name": manager, "namespace": "another-system",
                          "annotations": {"meta.helm.sh/release-name": "invalid\nprivate"}},
             "spec": {"replicas": 0}},
            {"metadata": {"name": manager, "namespace": "manual"}},
        ]
        self.assertEqual(self.inspect({"deployments": deployments, "helm": "custom-demo"}), [
            "deployment/demo-system/" + manager + " (Helm release custom-demo)",
            "deployment/another-system/" + manager,
            "deployment/manual/" + manager,
        ])
        with patch.object(guard, "read", return_value="{}"), self.assertRaises(KeyError):
            list(guard.operator_deployments())

    def test_unexpected_context_and_api_failure(self):
        with patch.object(guard, "read", return_value="wrong") as read:
            with self.assertRaises(RuntimeError):
                guard.pending("expected")
            self.assertEqual(read.call_count, 1)
        with patch.object(guard, "read", side_effect=subprocess.CalledProcessError(1, "kubectl")):
            with self.assertRaises(subprocess.CalledProcessError):
                guard.pending("expected")

    def test_wait_and_timeout(self):
        with patch.object(guard, "pending", side_effect=[["namespace"], []]), patch.object(guard.time, "sleep") as sleep:
            guard.check("123456789012", "us-west-1", "test")
            sleep.assert_called_once()
        with patch.object(guard, "pending", return_value=["release"]), patch.object(guard.time, "monotonic", side_effect=[0, 301]):
            with self.assertRaises(RuntimeError):
                guard.check("123456789012", "us-west-1", "test")


if __name__ == "__main__":
    unittest.main()
