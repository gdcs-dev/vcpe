#!/usr/bin/env bash
set -euo pipefail

rm -f /app/data/webconfig.sqlite /app/data/webconfig.sqlite-wal /app/data/webconfig.sqlite-shm
mkdir -p /app/data

# XConf (Cassandra, then xconfwebconfig on 127.0.0.1:9001) starts in the
# background and takes a minute or so; WebConfig answers at once.
exec /usr/local/bin/vcpe-healthd \
    --probe webconfig=/usr/local/bin/webconfig-health-probe \
    --probe xconf=/usr/local/bin/xconf-health-probe \
    --run '/usr/local/bin/start-xconf & exec /usr/local/bin/webconfig -f /etc/webconfig/webconfig.conf'