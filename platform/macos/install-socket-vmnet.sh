#!/bin/sh
# socket_vmnet's bridge onto Mac adapters, for vcpe's macvlan networks on
# macOS (README.md): set up once per adapter, as root. Everything else
# (the relays, the vfkit wrapper, the machine's NICs) `vcpe up` does as you.
#
#   sudo platform/macos/install-socket-vmnet.sh en10 en13             install (or update) and start
#   sudo platform/macos/install-socket-vmnet.sh uninstall en10 en13   stop and remove
#
# socket_vmnet (lima-vm, Apache-2.0) bridges ADAPTER with vmnet.framework in
# bridged mode and offers its frames on /var/run/socket_vmnet.bridged.ADAPTER,
# where vcpe's relay for the adapter (`vcpe relay`) joins it. The binary is
# copied from Homebrew's (`brew install socket_vmnet`) to a root-owned
# /opt/socket_vmnet: Homebrew's tree is yours, and a daemon run as root must
# not run a file you can replace (lima-vm's advice). launchd keeps it running
# and starts it at boot. Adapted from unity-os tools/board/vmnet/install.sh.
set -eu
[ "$(id -u)" = 0 ] || { echo "socket_vmnet: run as root (sudo $0 $*)" >&2; exit 1; }
mode=install
if [ "${1-}" = uninstall ]; then mode=uninstall; shift; fi
[ $# -gt 0 ] || { echo "usage: sudo $0 [uninstall] ADAPTER..." >&2; exit 2; }
for iface in "$@"; do
    # enN, N of one to three digits, as vcpe accepts: the name goes into
    # paths this writes and removes as root.
    case $iface in en[0-9]|en[0-9][0-9]|en[0-9][0-9][0-9]) ;; *) echo "socket_vmnet: $iface is not an enN adapter" >&2; exit 2 ;; esac
done

if [ $mode = install ]; then
    # brew by its path too: sudo's secure_path has no /opt/homebrew/bin.
    brew=$(command -v brew || { [ -x /opt/homebrew/bin/brew ] && echo /opt/homebrew/bin/brew; } || echo /usr/local/bin/brew)
    src=$(sudo -u "${SUDO_USER:-root}" "$brew" --prefix socket_vmnet 2>/dev/null)/bin/socket_vmnet
    [ -x "$src" ] || { echo "socket_vmnet: no $src (brew install socket_vmnet)" >&2; exit 1; }
    install -d -o root -g wheel -m 755 /opt/socket_vmnet /opt/socket_vmnet/bin
    install -o root -g wheel -m 755 "$src" /opt/socket_vmnet/bin/socket_vmnet
fi

for IFACE in "$@"; do
    LABEL=dev.vcpe.socket_vmnet.$IFACE
    PLIST=/Library/LaunchDaemons/$LABEL.plist
    SOCK=/var/run/socket_vmnet.bridged.$IFACE
    launchctl bootout system "$PLIST" 2>/dev/null || true
    if [ $mode = uninstall ]; then
        rm -f "$PLIST" "$SOCK"
        echo "socket_vmnet: $LABEL removed"
        continue
    fi
    cat > "$PLIST" <<PL
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key><string>$LABEL</string>
    <key>ProgramArguments</key>
    <array>
        <string>/opt/socket_vmnet/bin/socket_vmnet</string>
        <string>--vmnet-mode=bridged</string>
        <string>--vmnet-interface=$IFACE</string>
        <string>$SOCK</string>
    </array>
    <key>RunAtLoad</key><true/>
    <key>KeepAlive</key><true/>
    <key>StandardErrorPath</key><string>/var/log/socket_vmnet.$IFACE.log</string>
    <key>StandardOutPath</key><string>/var/log/socket_vmnet.$IFACE.log</string>
    <key>UserName</key><string>root</string>
</dict>
</plist>
PL
    chown root:wheel "$PLIST"
    chmod 644 "$PLIST"
    launchctl bootstrap system "$PLIST"
    for _ in 1 2 3 4 5 6 7 8 9 10; do [ -S "$SOCK" ] && break; sleep 0.5; done
    [ -S "$SOCK" ] || { echo "socket_vmnet: no $SOCK yet (see /var/log/socket_vmnet.$IFACE.log)" >&2; exit 1; }
    echo "socket_vmnet: $LABEL bridging $IFACE on $SOCK"
done

if [ $mode = uninstall ] && ! ls /Library/LaunchDaemons/dev.vcpe.socket_vmnet.*.plist >/dev/null 2>&1; then
    rm -rf /opt/socket_vmnet
    echo "socket_vmnet: /opt/socket_vmnet removed"
fi
