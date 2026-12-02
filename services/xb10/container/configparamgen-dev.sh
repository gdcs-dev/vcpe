#!/bin/sh
# Development front for configparamgen, the tool that decrypts a device's
# stored credentials (meta-rdk-container's vcpe/Containerfile installs it as
# /usr/bin/configparamgen and keeps the image's own as configparamgen.rdk).
#
#   configparamgen jx <name> <destination>
#
# copies development credential <name> from the simulator's credential store
# (/etc/rdkb-sim/rdkconfig, which the C clients already read through
# mountutils.bbappend) to <destination>, a file or /dev/stdout. Shell clients
# reach it through rdkssacli; mtlsUtils.sh, for example, asks for the device
# certificate's password as kquhqtoczcbx. Everything else, including names
# not in the store, goes to the image's configparamgen unchanged. Only vCPE's
# development credentials are in the store.
store=/etc/rdkb-sim/rdkconfig
if [ "${1:-}" = jx ] && [ $# -ge 3 ]; then
    name=$(basename "$2")
    if [ -f "$store/$name" ]; then
        case "$3" in
            /dev/stdout|-) exec cat "$store/$name" ;;
            *) umask 077; exec cp "$store/$name" "$3" ;;
        esac
    fi
fi
if [ -x /usr/bin/configparamgen.rdk ]; then
    exec /usr/bin/configparamgen.rdk "$@"
fi
exit 126 # as the image's configparamgen does without its decryptor
