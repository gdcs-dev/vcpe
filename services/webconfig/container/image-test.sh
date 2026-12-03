#!/usr/bin/env bash
set -euo pipefail

image=${WEBCONFIG_IMAGE:-localhost/vcpe-webconfig:test}
name="vcpe-webconfig-image-test-$$"

cleanup() {
    podman rm --force "$name" >/dev/null 2>&1 || true
}
trap cleanup EXIT

podman run --detach --name "$name" "$image" >/dev/null
# Healthy needs XConf too, which starts after Cassandra (about 40 s).
for _ in $(seq 1 240); do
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

# Status reports from devices (WebPA events delivered by caduceus) update the
# stored subdoc state. 02446bc1b416 fetched its config above, so its subdocs
# are in deployment (3); a signed success report makes one deployed (1), a
# failed one records failure (4).
secret=vcpe-dev-webconfig-webhook
device=02446BC1B416
subdoc_header() { # subdoc header-name
    podman exec "$name" curl --fail --silent --show-error --dump-header - --output /dev/null \
        "http://127.0.0.1:9000/api/v1/device/$device/document/$1" | tr -d '\r' | sed -n "s/^$2: //p"
}
post_event() { # body signature device-name -> HTTP status
    printf '%s' "$1" | podman exec -i "$name" curl --silent --output /dev/null --write-out '%{http_code}' \
        -X POST -H 'Content-Type: application/json' -H "X-Webpa-Signature: $2" \
        -H "X-Webpa-Device-Name: $3" -H 'X-Webpa-Event: subdoc-report/x/status' \
        --data-binary @- http://127.0.0.1:9000/vcpe/webpa-events
}
sign() { printf 'sha1=%s' "$(printf '%s' "$1" | openssl dgst -sha1 -hmac "$secret" | sed 's/^.* //')"; }

[ "$(subdoc_header lan X-Subdocument-State)" = 3 ]
lan_version=$(subdoc_header lan X-Subdocument-Version)
lan_success="{\"device_id\":\"mac:02446bc1b416\",\"namespace\":\"lan\",\"application_status\":\"success\",\"version\":\"$lan_version\"}"
[ "$(post_event "$lan_success" sha1=0000 mac:02446bc1b416)" = 401 ]
[ "$(post_event "$lan_success" "$(sign "$lan_success")" mac:020000000002)" = 403 ]
[ "$(subdoc_header lan X-Subdocument-State)" = 3 ]
[ "$(post_event "$lan_success" "$(sign "$lan_success")" mac:02446bc1b416)" = 200 ]
[ "$(subdoc_header lan X-Subdocument-State)" = 1 ]

webui_version=$(subdoc_header webui X-Subdocument-Version)
webui_failed="{\"device_id\":\"mac:02446bc1b416\",\"namespace\":\"webui\",\"application_status\":\"failed\",\"error_code\":190,\"error_details\":\"doc_unsupported\",\"version\":\"$webui_version\"}"
[ "$(post_event "$webui_failed" "$(sign "$webui_failed")" mac:02446bc1b416)" = 200 ]
[ "$(subdoc_header webui X-Subdocument-State)" = 4 ]
[ "$(subdoc_header webui X-Subdocument-Error-Code)" = 190 ]

# XConf, through the webconfig server on port 9000: for a model with no data, RFC
# feature control answers with an empty feature list and DCM settings are not
# found (XConf's own 404, not the front's 503).
# A model without default data gets an empty feature list.
q='estbMacAddress=02:44:6B:C1:B4:16&model=VCPE-TEST&firmwareVersion=RDKB_DEV&env=DEV&partnerId=comcast'
rfc=$(podman exec "$name" curl --fail --silent --show-error "http://127.0.0.1:9000/featureControl/getSettings?$q")
[ "$rfc" = '{"featureControl":{"features":[]}}' ]
dcm=$(podman exec "$name" curl --silent --write-out ' %{http_code}' "http://127.0.0.1:9000/loguploader/getSettings?$q")
[[ "$dcm" == *'settings not found'*' 404' ]]

# HTTPS with client certificates on :9443 (vCPE's dev PKI): without a client
# certificate the handshake fails; with the dev gateway certificate XConf
# answers as on port 9000, and the request is logged with that certificate.
pki="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../xb10/container/pki" && pwd)"
podman cp "$pki/devicecert_1.pk12" "$name:/tmp/devicecert_1.pk12"
url="https://localhost:9443/featureControl/getSettings?$q"
if podman exec "$name" curl --silent --output /dev/null --cacert /etc/webconfig/tls/ca.crt "$url"; then
    echo "HTTPS accepted a client without a certificate" >&2
    exit 1
fi
tls_rfc=$(podman exec "$name" curl --fail --silent --show-error --cacert /etc/webconfig/tls/ca.crt \
    --cert-type P12 --cert "/tmp/devicecert_1.pk12:$(cat "$pki/devicecert_1.pass")" "$url")
[ "$tls_rfc" = '{"featureControl":{"features":[]}}' ]
logs=$(podman logs "$name" 2>&1)
grep --quiet '"client_cert":"vCPE development gateway"' <<<"$logs"

# Default data (container/xconf/defaults, vcpe-xconf-seed): the XB10 model gets
# every captured RFC feature plus the TR-181 feature, with the development
# account ID and no URL other than vCPE's XConf.
fixture_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/xconf/defaults"
xb10_rfc=$(podman exec "$name" curl --fail --silent --show-error \
    "http://127.0.0.1:9000/featureControl/getSettings?estbMacAddress=02:44:6B:C1:B4:16&model=SG417DBCT&firmwareVersion=RDKB_DEV&env=DEV&partnerId=comcast")
want=$(python3 -c 'import json,sys; print(len(json.load(open(sys.argv[1]))["XconfFeature"]))' "$fixture_dir/rfc-xb10.json")
got=$(python3 -c 'import json,sys; print(len(json.loads(sys.stdin.read())["featureControl"]["features"]))' <<<"$xb10_rfc")
[ "$got" = "$want" ] || { echo "XB10 RFC features: got $got, want $want" >&2; exit 1; }
grep --quiet '"tr181.Device.DeviceInfo.X_RDKCENTRAL-COM_RFC.Feature.AccountInfo.AccountID":"1234567890123456789"' <<<"$xb10_rfc"
if grep -oE 'https?://[^"]+' <<<"$xb10_rfc" | grep -v '^https://xconfwebconfig:9443'; then
    echo "XB10 RFC answer holds URLs other than vCPE's XConf" >&2
    exit 1
fi
# A simulator must not reboot itself: rfcMgr schedules a maintenance-window
# reboot for TR-181 values in an effectiveImmediate feature, so no feature
# carrying values is one, and AutoReboot is off.
python3 -c '
import json, sys
bad = [f["name"] for f in json.loads(sys.stdin.read())["featureControl"]["features"]
       if f["effectiveImmediate"] and f["configData"]]
sys.exit("effectiveImmediate features with TR-181 values (reboot): %s" % bad if bad else 0)
' <<<"$xb10_rfc"
grep --quiet '"tr181.Device.DeviceInfo.X_RDKCENTRAL-COM_RFC.Feature.AutoReboot.Enable":"false"' <<<"$xb10_rfc"

# DCM and Telemetry 2.0 defaults (dcm-t2-xb10.json): the XB10 model gets DCM
# settings and, from getT2Settings, the Telemetry 2.0 profile; log uploads
# and reports go to this container's receivers (server/uploads.go), and no
# other URL appears.
xb10_q='estbMacAddress=02:44:6B:C1:B4:16&model=SG417DBCT&firmwareVersion=RDKB_DEV&env=DEV&partnerId=comcast&version=2'
t2=$(podman exec "$name" curl --fail --silent --show-error "http://127.0.0.1:9000/loguploader/getT2Settings?$xb10_q")
python3 -c '
import json, sys
s = json.loads(sys.stdin.read())
assert s["urn:settings:CheckOnReboot"] is True, s
assert s["urn:settings:LogUploadSettings:UploadRepository:URL"] == "https://xconfwebconfig:9443/vcpe/logs/s3", s
p = s["urn:settings:TelemetryProfile"]
assert p["telemetryProfile:name"] == "vCPE SG417DBCT", p
assert p["uploadRepository:URL"] == "https://xconfwebconfig:9443/vcpe/telemetry", p
assert p["schedule"] == "*/15 * * * *", p
assert len(p["telemetryProfile"]) >= 10, p
' <<<"$t2"
podman exec "$name" curl --fail --silent --show-error --output /dev/null "http://127.0.0.1:9000/loguploader/getSettings?$xb10_q"
if grep -oE 'https?://[^"]+' <<<"$t2" | grep -v '^https://xconfwebconfig:9443/vcpe/'; then
    echo "XB10 DCM answer holds URLs other than vCPE's receivers" >&2
    exit 1
fi

# The receivers, as an XB10 uses them: a report posted with the device
# certificate is kept and listed; a log upload asks for a one-time URL with
# the device certificate, then PUTs the archive to :9444 without one, and the
# URL does not work twice.
mtls=(--fail --silent --show-error --cacert /etc/webconfig/tls/ca.crt
    --cert-type P12 --cert "/tmp/devicecert_1.pk12:$(cat "$pki/devicecert_1.pass")")
podman exec "$name" curl "${mtls[@]}" --header 'Content-Type: application/json' \
    --data '{"Report":[{"UPTIME":"42"}]}' https://localhost:9443/vcpe/telemetry
reports=$(podman exec "$name" curl --fail --silent --show-error http://127.0.0.1:9000/vcpe/telemetry)
grep --quiet '"UPTIME":"42"' <<<"$reports"
put_url=$(podman exec "$name" curl "${mtls[@]}" --data 'filename=02446BC1B416_Logs_test.tgz' \
    https://localhost:9443/vcpe/logs/s3)
[[ "$put_url" == https://localhost:9444/vcpe/logs/upload/*/02446BC1B416_Logs_test.tgz ]]
podman exec "$name" sh -c 'echo test-archive > /tmp/test.tgz'
podman exec "$name" curl --fail --silent --show-error --cacert /etc/webconfig/tls/ca.crt \
    --upload-file /tmp/test.tgz "$put_url"
if podman exec "$name" curl --fail --silent --cacert /etc/webconfig/tls/ca.crt \
    --upload-file /tmp/test.tgz "$put_url"; then
    echo "a log upload URL worked twice" >&2
    exit 1
fi
archives=$(podman exec "$name" curl --fail --silent --show-error http://127.0.0.1:9000/vcpe/logs)
archive=$(python3 -c 'import json,sys; a=json.loads(sys.stdin.read()); assert len(a)==1, a; print(a[0]["file"])' <<<"$archives")
[ "$(podman exec "$name" curl --fail --silent --show-error "http://127.0.0.1:9000/vcpe/logs/$archive")" = test-archive ]
