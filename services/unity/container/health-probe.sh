#!/bin/sh
# unity-health-probe CHECK: one of vcpe-healthd's readiness checks for Unity.
# vcpe-healthd runs in netns vcpe-health, out of Unity's firewall; it asks
# unityd over its API socket, which is on the shared filesystem.
#
#   unityd    the daemon answers on its socket
#   config    no configuration health signal is raised (config.*, such as
#             config.layers-dropped: a layer was rejected at start)
#   upstream  the wan is up: it holds a DHCP lease
#   home      the home network is not down (with fewer than three lan ports
#             it is degraded, by the absent ones, which is expected)
#   wifi      every BSS is up (only checked when the service has radios)
set -u
sock=${UNITY_SOCKET:-/run/unity/api.sock}

unity() { /usr/bin/unity --socket "$sock" "$@"; }

case "${1:-}" in
unityd)
    unity version >/dev/null
    ;;
config)
    out=$(unity get core.health) || exit 1
    ! printf '%s\n' "$out" | grep -q "code: config\."
    ;;
upstream)
    out=$(unity get model.upstream wan) || exit 1
    printf '%s\n' "$out" | grep -q "{condition: up"
    ;;
home)
    out=$(unity get model.network home) || exit 1
    ! printf '%s\n' "$out" | grep -q "condition: {down"
    ;;
wifi)
    out=$(unity get wifi.bss) || exit 1
    total=$(printf '%s\n' "$out" | grep -c "self/wifi.bss/")
    up=$(printf '%s\n' "$out" | grep "self/wifi.bss/" | grep -c "state: up")
    [ "$total" -gt 0 ] && [ "$up" -eq "$total" ]
    ;;
*)
    echo "usage: unity-health-probe unityd|config|upstream|home|wifi" >&2
    exit 2
    ;;
esac
