#!/usr/bin/env bash
# Live proof of the unity gateway (manifests/dev/unity.yaml, as deployment
# unity-smoke, on subnets of its own): Unity leases its wan from the BNG and
# serves a WPA3 SSID on its 2.4, 5 and 6 GHz radios; the client joins it on
# the 5 GHz radio, leases from Unity and reaches the BNG through it; and Unity's
# health endpoint (served from netns vcpe-health) reports healthy.
# Opt-in: it brings up and tears down a real deployment, in vcpe's own state
# root, so its health port is reserved beside any running deployment's. Needs
# localhost/unity-base:latest and vCPE's radio manager (README, "Unity Gateway").
set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
if [[ "${VCPE_RUN_UNITY_SMOKE:-0}" != 1 ]]; then
    echo 'unity gateway smoke: SKIP (set VCPE_RUN_UNITY_SMOKE=1 to run the live proof)'
    exit 0
fi
command -v podman >/dev/null || { echo 'podman is required' >&2; exit 1; }
podman image exists localhost/unity-base:latest || {
    echo 'localhost/unity-base:latest is required: import it with IMAGE=unity-container-image meta-rdk-container/scripts/podman-import.sh (README, "Unity Gateway")' >&2
    exit 1
}

name=unity-smoke
work_dir=$(mktemp -d "${TMPDIR:-/tmp}/vcpe-unity-smoke.XXXXXX")
manifest=$work_dir/$name.yaml
vcpe_bin=${VCPE_BIN:-$work_dir/vcpe}
started=false

cleanup() {
    local status=$?
    if [[ "$started" == true ]] && ! "$vcpe_bin" down --name "$name" --force >/dev/null; then
        echo "unity gateway smoke: teardown of $name failed; remove it with: vcpe down --name $name --force" >&2
        exit 1
    fi
    rm -rf -- "$work_dir"
    exit "$status"
}
trap cleanup EXIT

if [[ -z "${VCPE_BIN:-}" ]]; then
    (cd "$repo_root/controlplane" && go build -o "$vcpe_bin" ./cmd/vcpe)
fi

# The dev manifest under another name, on subnets of its own, so a running
# unity deployment is left alone.
sed -e "s/^  name: unity\$/  name: $name/" \
    -e 's/10\.10\.40\./10.10.41./g' -e 's/10\.7\.220\./10.7.221./g' \
    "$repo_root/manifests/dev/unity.yaml" >"$manifest"
grep -q "name: $name" "$manifest" || { echo 'could not rename the deployment' >&2; exit 1; }

cd "$repo_root"
started=true
"$vcpe_bin" up --manifest "$manifest"

unity=$name-unity-1
client=$name-client-1
wait_for() {
    local what=$1
    shift
    for _ in $(seq 1 45); do
        "$@" >/dev/null 2>&1 && return 0
        sleep 2
    done
    echo "unity gateway smoke: timed out waiting for $what" >&2
    return 1
}

wait_for "Unity's wan lease" podman exec "$unity" /usr/local/bin/unity-health-probe upstream
wait_for "Unity's BSSes" podman exec "$unity" /usr/local/bin/unity-health-probe wifi
wait_for "the client's association and lease" sh -c "podman exec $client cat /run/vcpe/client/status | grep -q 'state=ready'"
status=$(podman exec "$client" cat /run/vcpe/client/status)
for want in 'medium=rf5' 'ipv4=192\.168\.1\.'; do
    grep -q "$want" <<<"$status" || {
        echo "unity gateway smoke: the client's status lacks $want:" >&2
        echo "$status" >&2
        exit 1
    }
done
podman exec "$client" ping -c 2 -W 2 10.7.221.1 >/dev/null || {
    echo 'unity gateway smoke: the client cannot reach the BNG through Unity' >&2
    exit 1
}
for radio in radio0 radio1 radio2; do
    podman exec "$unity" unity --socket /run/unity/api.sock get wifi.bss "home.$radio" | grep -q 'state: up' || {
        echo "unity gateway smoke: Unity's $radio BSS is not up" >&2
        exit 1
    }
done
wait_for 'unity healthy in vcpe status' sh -c "'$vcpe_bin' status --name $name | grep -q 'health unity/0: healthy'"
# As on the board: Unity takes its time from the BNG's NTP server (DHCP option
# 42) and raises no health signal, its three lan ports all present.
wait_for "Unity's time from the BNG" sh -c "! podman exec $unity unity --socket /run/unity/api.sock get core.health | grep -q 'code: '"
# As the XB10 is: named by its RDK-B configuration (utopia's $hostname).
rdk_hostname=$(podman exec "$unity" sed -n 's/^\$hostname=//p' /etc/utopia/system_defaults)
[[ -n "$rdk_hostname" && "$(podman exec "$unity" hostname)" == "$rdk_hostname" ]] || {
    echo "unity gateway smoke: the hostname is not the RDK-B configuration's ($rdk_hostname)" >&2
    exit 1
}

# Nothing was renamed: Podman's names are what Unity's ports match.
podman exec "$unity" cat /run/vcpe/unity-layers/020-board-vcpe.toml | grep -q 'port.wan.match = { ifname = "eth'
echo 'unity gateway smoke: ok'
