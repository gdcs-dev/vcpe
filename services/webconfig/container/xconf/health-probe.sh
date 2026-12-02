#!/usr/bin/env bash
# XConf is healthy once xconfwebconfig answers its monitor endpoint (it runs
# after Cassandra and XConf's schema are up, container/xconf/start-xconf.sh)
# and the webconfig server on port 9000 forwards its device paths to it.
set -euo pipefail

curl --fail --silent --show-error --output /dev/null http://127.0.0.1:9001/monitor
# Through the front on port 9000: anything but 503 (XConf not reachable) is a
# routed answer; an empty configuration can legitimately be 404.
status=$(curl --silent --output /dev/null --write-out '%{http_code}' \
    'http://127.0.0.1:9000/loguploader/getSettings?estbMacAddress=02:00:00:00:00:01&model=XB10')
[ "$status" != 503 ] && [ "$status" != 000 ]
