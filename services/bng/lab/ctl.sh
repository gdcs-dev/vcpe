#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# The isp-lab sidecar's diagnostics port (isp-lab): one word a line, each
# answer ended by a line with a lone ".". Adapted from unity-os
# tools/linux-peer/isp/ctl.sh: the BNG publishes it on the host's loopback
# (lab.diagPort), so unity-os `tools/board/isp.py do` reaches it as it did
# the ISP VM's. Read-only but for svc.
#   wag      the WAG's processes, sockets, nft table and logs (wag.sh)
#   accepted the stations that accepted the hotspot's terms
#   cap      six seconds of the tunnel's frames, inside and out
#   svc …    the web services' faults (services.py: fault, dns, clear, show)
. /runtime-config/etc/isp-lab.env
export LAB_DEV LAB_PEM=/run/isp-lab/svc.pem
D=/usr/share/isp-lab
while read -r line; do
    case $line in
        wag)
            ps -o pid,args -e | grep -E "dnsmasq|portal|tcpdump" | grep -v grep
            ss -lntu 2>/dev/null
            nft list table ip wag 2>&1
            ip -br addr show hot0
            for f in /tmp/wag-portal.log /tmp/wag-garden.log /tmp/wag-dhcp.log; do echo "== $f"; tail -n 20 "$f" 2>/dev/null; done ;;
        accepted) nft list set ip wag accepted 2>&1 ;;
        cap)
            # Six seconds of the tunnel, inside (hot0) and outside (the access device).
            timeout 6 tcpdump -n -e -i hot0 -c 30 not udp port 67 > /tmp/cap-hot0 2>&1 &
            timeout 6 tcpdump -n -e -vv -i "$LAB_DEV" -c 30 proto gre > /tmp/cap-gre 2>&1 &
            wait
            echo "== hot0"; cat /tmp/cap-hot0
            echo "== $LAB_DEV gre"; cat /tmp/cap-gre ;;
        # services.py's faults and state, never its serve (the running one's).
        svc|svc\ fault\ *|svc\ dns\ *|svc\ dnsserver\ *|svc\ clear|svc\ show)
            python3 "$D/services.py" ${line#svc} 2>&1 ;;
        *) echo "isp ctl: wag | accepted | cap | svc fault|dns|dnsserver|clear|show …" ;;
    esac
    echo .
done
