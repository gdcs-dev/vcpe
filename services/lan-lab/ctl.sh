#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# The rig's LAN control port (lan-lab; adapted from unity-os
# tools/linux-peer/lan/ctl.sh): one command a line, devices.sh's, each
# answer ended by a line with a lone ".". unity-os tools/board/lan.py sends
# them from the Mac, over the port the manifest publishes on 127.0.0.1.
while read -r line; do
    sh /usr/share/lan-lab/devices.sh $line
    echo .
done
