#!/usr/bin/env bash
# Run the cluster suite with huge pages and restore the host on every normal exit.
set -euo pipefail
profile=$1
export IMG=$2 E2E_DOCKER_IMAGE=$2
shift 2
original=$(sysctl -n vm.nr_hugepages)
[[ $original =~ ^[0-9]+$ ]] || exit 1

if (( original >= 1280 )); then
    minikube -p "$profile" image load "$IMG"
    exec "$@"
fi

restart_profile() {
    minikube -p "$profile" stop && minikube -p "$profile" start
}

restore() {
    local status=$?
    trap - EXIT
    if ! sudo sysctl -w "vm.nr_hugepages=$original" || [[ $(sysctl -n vm.nr_hugepages) != "$original" ]]; then
        echo "Failed to restore vm.nr_hugepages=$original" >&2
        status=1
    fi
    restart_profile || status=1
    exit "$status"
}

trap restore EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
sudo sysctl -w vm.nr_hugepages=1280
[[ $(sysctl -n vm.nr_hugepages) == 1280 ]] || { echo "Huge page allocation incomplete" >&2; exit 1; }
restart_profile
minikube -p "$profile" image load "$IMG"
"$@"
