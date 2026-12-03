#!/usr/bin/env bash
# Build the XConf data service config from upstream's sample
# (config/sample_xconfwebconfig.conf at the pinned revision):
#   make-config.sh SAMPLE OUTPUT
#
# Development settings: listen on 127.0.0.1:9001 (the webconfig server on
# port 9000 forwards XConf's paths to it), no token API, tracing or metrics,
# JSON logs at info, and every external service it could call (SAT token,
# device, account, tagging and group services) pointed at a closed local
# port, so nothing leaves the container. Those integrations are disabled in
# the sample already; the SAT token fetch at startup is attempted regardless
# and fails at once. Cassandra is the container's own (127.0.0.1).
set -euo pipefail
sample=$1
out=$2

sed -E \
    -e 's/^([[:space:]]*token_api_enabled[[:space:]]*=[[:space:]]*)true/\1false/' \
    -e '/^[[:space:]]*otel[[:space:]]*\{/,/\}/ s/^([[:space:]]*enabled[[:space:]]*=[[:space:]]*)true/\1false/' \
    -e '/^[[:space:]]*server[[:space:]]*\{/,/\}/ s/^([[:space:]]*port[[:space:]]*=[[:space:]]*)9000/\19001/' \
    -e '/^[[:space:]]*server[[:space:]]*\{/,/\}/ s/^([[:space:]]*metrics_enabled[[:space:]]*=[[:space:]]*)true/\1false/' \
    -e '/^[[:space:]]*log[[:space:]]*\{/,/\}/ s/^([[:space:]]*level[[:space:]]*=[[:space:]]*)"debug"/\1"info"/' \
    -e '/^[[:space:]]*log[[:space:]]*\{/,/\}/ s/^([[:space:]]*format[[:space:]]*=[[:space:]]*)"text"/\1"json"/' \
    -e 's#^([[:space:]]*(host|consumer_host)[[:space:]]*=[[:space:]]*)"https?://[^"]*"#\1"http://127.0.0.1:1"#' \
    "$sample" >"$out"

fail() { echo "make-config.sh: $*" >&2; exit 1; }
grep -Eq '^[[:space:]]*token_api_enabled[[:space:]]*=[[:space:]]*false' "$out" || fail "token_api_enabled not disabled"
grep -Eq '^[[:space:]]*port[[:space:]]*=[[:space:]]*9001' "$out" || fail "server port not set to 9001"
grep -Eq '^[[:space:]]*metrics_enabled[[:space:]]*=[[:space:]]*false' "$out" || fail "metrics not disabled"
grep -Eq '^[[:space:]]*format[[:space:]]*=[[:space:]]*"json"' "$out" || fail "log format not json"
if grep -nE '"https?://' "$out" | grep -v '127\.0\.0\.1'; then
    fail "external URLs left in the config (above)"
fi
if sed -n '/^[[:space:]]*otel[[:space:]]*{/,/}/p' "$out" | grep -Eq '^[[:space:]]*enabled[[:space:]]*=[[:space:]]*true'; then
    fail "tracing not disabled"
fi
