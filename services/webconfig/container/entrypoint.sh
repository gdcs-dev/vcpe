#!/usr/bin/env bash
set -euo pipefail

rm -f /app/data/webconfig.sqlite /app/data/webconfig.sqlite-wal /app/data/webconfig.sqlite-shm
mkdir -p /app/data

exec /usr/local/bin/vcpe-healthd \
    --probe webconfig=/usr/local/bin/webconfig-health-probe \
    --run 'exec /usr/local/bin/webconfig -f /etc/webconfig/webconfig.conf'