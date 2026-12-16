#!/usr/bin/env python3
"""Render the documented Helm scope examples locally, without running shell snippets."""
import re
import shlex
import subprocess
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
CHART = ROOT / "charts/marklogic-operator-kubernetes"


def check_manager_rbac(output, watched, release_ns):
    # The chart also creates a storage reader and leader-election roles.
    # Check only the manager resources, including unexpected or duplicate grants.
    expected = []
    if watched is None:
        expected = [("ClusterRole", ""), ("ClusterRoleBinding", "")]
    else:
        for namespace in set(watched.split(",")) | {release_ns}:
            expected.extend([("Role", namespace), ("RoleBinding", namespace)])
    actual = re.findall(
        r"^kind: ((?:Cluster)?Role(?:Binding)?)\nmetadata:\n"
        r'  name: marklogic-operator-manager-role(?:binding)?\n(?:  namespace: "([^"]+)"\n)?',
        output, re.M,
    )
    if sorted(actual) != sorted(expected):
        raise ValueError(f"Unexpected manager RBAC for scope {watched!r}: {actual}")


def check_examples(path):
    values = None
    count = 0
    text = (ROOT / path).read_text(encoding="utf-8").replace("\\\n", " ")
    for match in re.finditer(r"^cat > values.yaml <<EOF\n([\s\S]*?)^EOF$|^helm (?:install|upgrade) marklogic-operator .+$", text, re.M):
        if match[1] is not None:
            values = match[1]
            continue
        args = shlex.split(match[0])[4:]
        args = [a for a in args if a not in ("--install", "--create-namespace") and not a.startswith("--version=")]
        release_ns = args[args.index("--namespace") + 1]
        watched = None
        if "-f" in args:
            pos = args.index("-f") + 1
            if args[pos] != "values.yaml" or not values:
                raise ValueError(f"Missing inline values for {match[0]}")
            args[pos] = "-"
            watched = ",".join(re.findall(r"^    - (\S+)$", values, re.M))
        elif "scope.type=namespace" in args:
            watched = next((a.split("=", 1)[1].replace(r"\,", ",") for a in args
                            if a.startswith("scope.watchNamespaces=")), release_ns)
        for mode in ([], ["--is-upgrade"]):
            command = ["helm", "template", "marklogic-operator", str(CHART), *mode, *args]
            output = subprocess.run(command, input=values if "-f" in args else "", universal_newlines=True,
                                    check=True, stdout=subprocess.PIPE).stdout
            check_manager_rbac(output, watched, release_ns)
            found = re.search(r'name: WATCH_NAMESPACE\s+value: "([^"]+)"', output)
            if (found and found[1]) != watched or f"--metrics-secure={str(watched is None).lower()}" not in output:
                raise ValueError(f"Wrong watch scope or metrics in {path}: {match[0]}")
        count += 1
    return count


if __name__ == "__main__":
    for doc, expected in [("README.md", 4), ("docs/operator-scope-configuration.md", 8)]:
        checked = check_examples(doc)
        if checked != expected:
            raise ValueError(f"{doc}: expected {expected} commands, found {checked}")
        print(f"{doc}: {checked} examples passed install and upgrade rendering")
