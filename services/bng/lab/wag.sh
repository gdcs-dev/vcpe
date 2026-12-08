#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# The rig's hotspot WAG, run by the isp-lab sidecar (isp-lab) in the BNG's
# network namespace: the ISP's end of the board's softGRE tunnel. Adapted
# from unity-os tools/linux-peer/isp/wag.sh (ADR-0056), which ran it in the
# rig's ISP VM; settings come from isp-lab.env, not the VM's kernel line.
#   - the tunnel: a gretap from the BNG's access address ($LAB_ADDR) to the
#     board ($WAG_PEER), the hotspot's VLAN ($WAG_VLAN) on it as hot0, MTU
#     1400 (RDK-B's);
#   - the hotspot's L2 domain: 10.99.0.1/24 on hot0, dnsmasq leasing
#     10.99.0.100-199 with the portal's API (RFC 8910, option 114) and MTU
#     1400 (option 26), logging each request's option 82 (the board's);
#   - the walled garden: a station not yet accepted reaches only the
#     gateway; its DNS (any name) answers 10.99.0.1, its web (TCP 80, any
#     address) goes to the portal; then the internet, through the BNG's
#     MASQUERADE out its management interface;
#   - the portal (portal.py): the terms, and on accepting, the station's
#     address in the nft set `accepted` for $WAG_SESSION s, then walled
#     again until it accepts again.
# The board answers the keepalive's ICMP itself: the BNG's own address.

say() { echo "WAG $*"; }
ME=$LAB_ADDR
BOARD=$WAG_PEER
VLAN=${WAG_VLAN:-102}
KEY=${WAG_KEY:-}
SESSION=${WAG_SESSION:-300}
GW=10.99.0.1
D=/usr/share/isp-lab

# A restarted sidecar finds the last one's tunnel and table in the shared
# namespace, and a restarted container its files in /tmp (the logs owned by
# dnsmasq's user, which a new dnsmasq cannot reopen): start clean.
ip link del wag0 2>/dev/null
nft delete table ip wag 2>/dev/null
rm -f /tmp/wag-dhcp.log /tmp/wag-garden.log /tmp/wag-dnsmasq.leases /tmp/wag-portal.log

ip link add wag0 type gretap local "$ME" remote "$BOARD" ttl 64 ${KEY:+key $KEY} || { say "FAILED: gretap"; exit 1; }
# A fixed MAC, as a WAG's is: gretap's is random each start, and a
# station's ARP entry for the gateway would go stale at every restart.
ip link set wag0 address 02:00:00:00:07:10
# IPv6 off on the tunnel itself: its link-local chatter, untagged, is
# no station's and the board drops it as not VLAN $VLAN.
sysctl -q -w net.ipv6.conf.wag0.disable_ipv6=1
ip link set wag0 up
if [ "$VLAN" != 0 ]; then
    ip link add link wag0 name hot0 type vlan id "$VLAN"
else
    ip link add hot0 type bridge && ip link set wag0 master hot0
fi
ip link set wag0 mtu 1462
ip link set hot0 mtu 1400
ip link set hot0 up
ip addr add "$GW/24" dev hot0

cat > /tmp/wag.nft <<NFT
table ip wag {
    set accepted { type ipv4_addr; flags timeout; timeout ${SESSION}s; }
    chain pre {
        type nat hook prerouting priority dstnat;
        iifname "hot0" ip saddr != @accepted udp dport 53 dnat to $GW:5353
        iifname "hot0" ip saddr != @accepted ip daddr != $GW tcp dport 80 dnat to $GW:80
    }
    chain walled {
        type filter hook forward priority filter;
        iifname "hot0" ip saddr != @accepted counter drop
    }
}
NFT
nft -f /tmp/wag.nft || say "FAILED: nft"

# The hotspot's DHCP and DNS (for stations online, through the BNG's own
# resolver on 127.0.0.1), and the walled garden's resolver (every name the
# portal).
cat > /tmp/wag-dnsmasq.conf <<CONF
interface=hot0
bind-interfaces
except-interface=lo
no-resolv
server=127.0.0.1
dhcp-range=10.99.0.100,10.99.0.199,255.255.255.0,3600s
dhcp-option=option:router,$GW
dhcp-option=option:dns-server,$GW
dhcp-option=26,1400
dhcp-option=114,"http://$GW/api"
dhcp-leasefile=/tmp/wag-dnsmasq.leases
log-dhcp
log-facility=/tmp/wag-dhcp.log
pid-file=/run/wag-dnsmasq.pid
CONF
dnsmasq -C /tmp/wag-dnsmasq.conf || say "FAILED: dnsmasq"
cat > /tmp/wag-garden.conf <<CONF
listen-address=$GW
bind-interfaces
port=5353
no-resolv
no-hosts
address=/#/$GW
log-queries
log-facility=/tmp/wag-garden.log
pid-file=/run/wag-garden.pid
CONF
dnsmasq -C /tmp/wag-garden.conf || say "FAILED: garden dnsmasq"
python3 "$D/portal.py" "$GW" "$SESSION" >/tmp/wag-portal.log 2>&1 &

# Option 82 as the board inserted it, one line per request.
tcpdump -l -n -i hot0 -vv udp port 67 2>/dev/null | awk '/Circuit-ID|Remote-ID|DHCP-Message/ { print "WAG dhcp: " $0; fflush() }' &
touch /tmp/wag-dhcp.log
tail -n0 -f /tmp/wag-dhcp.log | awk '/DHCPACK|DHCPOFFER|DHCPDISCOVER/ { print "WAG " $0; fflush() }' &
say "up: gretap $ME to $BOARD${KEY:+ key $KEY}, VLAN $VLAN as hot0, gateway $GW/24, leasing .100-.199, the portal on $GW:80, sessions of ${SESSION}s"
