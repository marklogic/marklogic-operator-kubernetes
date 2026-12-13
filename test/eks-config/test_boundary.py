# Copyright (c) 2026 Progress Software Corporation and/or its subsidiaries or affiliates. All Rights Reserved.
"""Offline tests. Never invoke Helm, AWS or kubectl."""
import subprocess
import unittest
from unittest.mock import patch

import check_boundary as guard


class BoundaryTest(unittest.TestCase):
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

    def inspect(self, data):
        def fake(*args):
            if args[:3] == ("kubectl", "config", "current-context"):
                return "expected"
            if args[:3] == ("kubectl", "get", "crd"):
                return data.get("definition", args[3])
            return data.get(args[2] if args[0] == "kubectl" else "helm", "")

        with patch.object(guard, "read", side_effect=fake):
            return guard.pending("expected")

    def test_empty_or_retained_definitions(self):
        self.assertEqual(self.inspect({"definition": ""}), [])
        self.assertEqual(self.inspect({"namespaces": "namespace/kube-system",
                                       "helm": "aws-load-balancer-controller"}), [])

    def test_leftovers(self):
        for key, value in [
            ("namespaces", "namespace/ml-ns-test"),
            ("namespaces", "namespace/mlop-upg-cluster-1234"),
            ("helm", "mlop-upg-ns-1234"),
            ("deployments", "marklogic-operator-controller-manager"),
            ("clusterroles,clusterrolebindings", "clusterrole/marklogic-operator-manager-role"),
            ("definition", "terminating"),
            (guard.CRDS[0], "marklogiccluster/example"),
            (guard.CRDS[1], "marklogicgroup/example"),
        ]:
            with self.subTest(key=key, value=value):
                self.assertTrue(self.inspect({key: value}))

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
