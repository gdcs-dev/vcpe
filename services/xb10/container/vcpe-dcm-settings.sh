#!/bin/sh
# Rebuild /tmp/DCMSettings.conf from the XConf DCM response Telemetry 2.0
# saved (vcpe-dcm-settings.path runs this whenever T2 writes it).
#
# With T2 enabled, T2 fetches the DCM settings (getT2Settings) and announces
# them to the DCM agent, which writes /tmp/DCMSettings.conf for the log
# uploader and other readers. The simulator has no DCM agent, and DCMscript.sh
# converts T2's response once at boot, before T2 has fetched it, so the file
# would stay empty. This does the same conversion as DCMscript.sh's
# processJsonResponse, each time the response changes.
set -eu
src=/nvram/.t2persistentfolder/DCMresponse.txt
out=/tmp/DCMSettings.conf
[ -s "$src" ] || exit 0

tmp=$(mktemp /tmp/vcpe-dcm.XXXXXX)
new=$(mktemp /tmp/vcpe-dcm-settings.XXXXXX)
trap 'rm -f "$tmp" "$new"' EXIT
sed -e 's/,"urn:/\n"urn:/g' -e 's/^{//' -e 's/}$//' "$src" > "$tmp"
echo >> "$tmp"
while IFS= read -r line; do
    if echo "$line" | grep -qi TelemetryProfile; then
        echo "$line" | sed -e 's/"header":"/"header" : "/g' -e 's/"content":"/"content" : "/g' -e 's/"type":"/"type" : "/g'
    else
        echo "$line" | sed -e 's/":/=/g' -e 's/"//g'
    fi
done < "$tmp" > "$new"
chmod 0644 "$new"
mv -f "$new" "$out"
echo "vcpe-dcm-settings: wrote $out from $src"
