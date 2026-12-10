#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# The rig's LAN devices (lan-lab; adapted from unity-os
# tools/linux-peer/lan/devices.sh): what one does, or all of them.
#   devices.sh up DEV|all       lease (udhcpc, asking for option 42), and keep renewing
#   devices.sh down DEV|all     release the lease and stop
#   devices.sh ntp DEV|all      ask the lease's NTP server the time (busybox ntpd -w: no clock set)
#   devices.sh status           each device's MAC, address and lease
#   devices.sh run DEV CMD…     a command in the device's namespace
set -u
which() {
    if [ "$1" = all ]; then ls /var/run/netns; else echo "$1"; fi
}
case ${1-} in
    up)
        for d in $(which "${2:-all}"); do
            rm -f "/tmp/$d.lease"
            # -b: into the background once leased, renewing; its lines to its log.
            ip netns exec "$d" env DEV="$d" udhcpc -i eth0 -b -t 6 -T 2 -O ntpsrv -x "hostname:$d" \
                -s /tmp/udhcpc.sh -p "/tmp/$d.pid" >>"/tmp/$d.log" 2>&1 </dev/null
            cat "/tmp/$d.lease" 2>/dev/null || echo "$d: no lease"
        done ;;
    down)
        for d in $(which "${2:-all}"); do
            [ -f "/tmp/$d.pid" ] && kill -USR2 "$(cat "/tmp/$d.pid")" 2>/dev/null && sleep 0.2
            [ -f "/tmp/$d.pid" ] && kill "$(cat "/tmp/$d.pid")" 2>/dev/null
            rm -f "/tmp/$d.pid" "/tmp/$d.lease" "/tmp/$d.ntp"
            echo "$d: released"
        done ;;
    ntp)
        for d in $(which "${2:-all}"); do
            srv=$(cat "/tmp/$d.ntp" 2>/dev/null)
            if [ -z "$srv" ]; then echo "$d: no NTP server in its lease"; continue; fi
            out=$(ip netns exec "$d" timeout 5 ntpd -n -q -w -d -p "$srv" 2>&1 | grep -m1 'reply from')
            echo "$d: ${out:-no reply from $srv}"
        done ;;
    status)
        for d in $(which all); do
            mac=$(ip -n "$d" -br link show eth0 | awk '{print $3}')
            addr=$(ip -n "$d" -4 -br addr show eth0 | awk '{print $3}')
            echo "$d $mac ${addr:-none} $(cut -d' ' -f2- "/tmp/$d.lease" 2>/dev/null)"
        done ;;
    run)
        d=$2; shift 2
        ip netns exec "$d" "$@" 2>&1 ;;
    *) echo "devices.sh: up|down|ntp DEV|all, status, run DEV CMD…" ;;
esac
