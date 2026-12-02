#!/usr/bin/env bash
set -euo pipefail

image=${WEBCONFIG_IMAGE:-localhost/vcpe-webconfig:test}
name="vcpe-webconfig-image-test-$$"

cleanup() {
    podman rm --force "$name" >/dev/null 2>&1 || true
}
trap cleanup EXIT

podman run --detach --name "$name" "$image" >/dev/null
for _ in $(seq 1 30); do
    if podman exec "$name" /usr/local/bin/vcpe-healthd --check >/dev/null 2>&1; then
        break
    fi
    sleep 1
done
podman exec "$name" /usr/local/bin/vcpe-healthd --check >/dev/null

response=$(mktemp)
trap 'rm -f "$response" "$response.headers"; cleanup' EXIT

# The subdocs every device should get: the top-level keys of fixture.json.
fixture="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/server/fixture.json"
subdocs=$(sed -nE 's/^  "([a-z0-9]+)": \{$/\1/p' "$fixture")
[ -n "$subdocs" ]

# Every device gets the development fixture on its first request: the
# colon-separated form the health probe uses and the bare lower-case MAC a
# gateway's webcfg sends, neither of them configured anywhere.
# The device form is fetched the way webcfg does after a boot (If-None-Match
# NONE-REBOOT), which upstream alone would treat as a factory reset (404).
for mac in 02:00:00:00:00:01 02446bc1b416; do
    inm=()
    [ "$mac" = 02446bc1b416 ] && inm=(--header 'Doc-Name: root' --header 'If-None-Match: NONE-REBOOT')
    # curl runs in the container, so the body comes back on stdout and the
    # headers on stderr (a path given to curl would be inside the container).
    podman exec "$name" curl --fail --silent --show-error --dump-header /dev/stderr ${inm[@]+"${inm[@]}"} \
        "http://127.0.0.1:9000/api/v1/device/$mac/config" >"$response" 2>"$response.headers"
    grep --quiet -i '^Content-Type: multipart/mixed' "$response.headers"
    # One multipart part per fixture subdoc, each a blob: "dataType" 12, which
    # Go msgpack writes as int64 (0xd3, seven zero bytes, 0x0c).
    for subdoc in $subdocs; do
        grep --quiet --text "^Namespace: $subdoc"$'\r'"\$" "$response"
    done
    blobs=$(LC_ALL=C tr -d '\000' <"$response" | LC_ALL=C grep --text --only-matching $'dataType\xd3\x0c' | wc -l)
    [ "$blobs" -eq "$(echo "$subdocs" | wc -w)" ]
    # privatessid must be a complete tri-band document: OneWifi rejects it
    # otherwise.
    for key in private_ssid_2g private_ssid_5g private_ssid_6g \
        private_security_2g private_security_5g private_security_6g; do
        grep --quiet --text "$key" "$response"
    done
    # No operator endpoints (hotspot) and no Gateway-only otelagent.
    if grep --quiet --text -e otelagent -e PublicHotspotData "$response"; then
        echo "unexpected subdoc in the fixture" >&2
        exit 1
    fi
done
