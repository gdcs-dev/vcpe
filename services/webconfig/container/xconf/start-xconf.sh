#!/usr/bin/env bash
# Start the XConf data service: a single-node Cassandra on 127.0.0.1, XConf's
# schema (upstream db/db_init.cql and db/db_create_tables.cql), then
# xconfwebconfig on 127.0.0.1:9001, which the webconfig server on port 9000
# fronts. Like WebConfig's SQLite store, Cassandra starts empty on every
# container start, then gets vCPE's default data (vcpe-xconf-seed).
#
# Settings (environment): XCONF_CASSANDRA_HEAP (default 512M), XCONF_START_TIMEOUT
# (seconds to wait for Cassandra, default 240).
set -euo pipefail

CASSANDRA_HOME=/opt/cassandra
CQLSH="$CASSANDRA_HOME/bin/cqlsh 127.0.0.1 9042"
log() { echo "start-xconf: $*"; }

rm -rf "$CASSANDRA_HOME/data" "$CASSANDRA_HOME/logs"
mkdir -p "$CASSANDRA_HOME/data" "$CASSANDRA_HOME/logs"

export MAX_HEAP_SIZE=${XCONF_CASSANDRA_HEAP:-512M}
export HEAP_NEWSIZE=128M
# -R: the container runs as root.
"$CASSANDRA_HOME/bin/cassandra" -R -p /run/cassandra.pid >"$CASSANDRA_HOME/logs/stdout.log" 2>&1

timeout=${XCONF_START_TIMEOUT:-240}
waited=0
until $CQLSH -e 'DESCRIBE KEYSPACES' >/dev/null 2>&1; do
    if [ "$waited" -ge "$timeout" ]; then
        log "Cassandra not up after ${timeout}s"
        tail -20 "$CASSANDRA_HOME/logs/system.log" >&2 || true
        exit 1
    fi
    sleep 2
    waited=$((waited + 2))
done
log "Cassandra up after ${waited}s"

cat /etc/xconf/db_init.cql /etc/xconf/db_create_tables.cql | $CQLSH
log "XConf schema loaded"

# The client insists on credentials; the single-node Cassandra's default
# authenticator (AllowAllAuthenticator) does not check them.
export DATABASE_USER=${DATABASE_USER:-cassandra}
export DATABASE_PASSWORD=${DATABASE_PASSWORD:-cassandra}

# vCPE's default XConf data (/etc/xconf/defaults/*.json, for example the XB10
# RFC features from scripts/xconf-rfc-from-capture), stored before XConf
# starts so it loads them.
/usr/local/bin/vcpe-xconf-seed -f /etc/xconf/xconfwebconfig.conf -d /etc/xconf/defaults
exec /usr/local/bin/xconfwebconfig -f /etc/xconf/xconfwebconfig.conf
