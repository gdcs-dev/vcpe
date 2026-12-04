#!/bin/bash
set -euo pipefail

source /etc/service-interfaces.env

mkdir -p /var/log/bng
mkdir -p /var/lib/dhcp
touch /var/log/bng/services.log
touch /var/lib/dhcp/dhcpd.leases /var/lib/dhcp/dhcpd6.leases

dnsmasq --keep-in-foreground --conf-file=/etc/dnsmasq.conf &
/usr/local/bin/management-dns.sh &
apachectl start
mosquitto -d
# NTPsec: its user is ntpsec (there is no ntp user, so -u ntp:ntp failed and
# ntpd never ran), and its default configuration is /etc/ntpsec/ntp.conf, not
# the rendered /etc/ntp.conf. That configuration serves time and never sets
# the clock, which is the host's (disable ntp kernel), so there is no -g.
ntpd -u ntpsec:ntpsec -c /etc/ntp.conf || true
dhcpd -4 -cf /etc/dhcp/dhcpd.conf ${DHCP4_INTERFACES} || true
dhcpd -6 -cf /etc/dhcp/dhcpd6.conf ${DHCP6_INTERFACES} || true
radvd -C /etc/radvd.conf -m logfile -l syslog || true

echo "services started" >> /var/log/bng/services.log
exec tail -f /var/log/bng/services.log