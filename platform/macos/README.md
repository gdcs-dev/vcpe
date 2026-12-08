# A physical Ethernet port for the Podman machine (macOS)

On macOS the Podman machine (applehv, run by vfkit) has one NIC, `enp0s1`,
on gvproxy's user-mode network. Nothing on it reaches a cable: a macvlan on
`enp0s1` talks only to gvproxy. The machine can't take a USB Ethernet adapter
either. Virtualization.framework passes no USB devices through to the guest,
and its bridged attachment needs an Apple entitlement vfkit lacks.

These files give the machine a second NIC, `enp0s2`, on one of this Mac's
Ethernet adapters. It goes through the same `socket_vmnet` bridge the board
rig's QEMU VMs use (`local.unity-rig.socket_vmnet.en10`, socket
`/var/run/socket_vmnet.bridged.en10`):

```
board's WAN jack ── en10 (AX88179B) ── socket_vmnet (vmnet bridged, root)
    ── vmnet-dgram-relay.py ── vfkit virtio-net ── enp0s2 in the Podman machine
    ── macvlan children (vcpe's macvlan networks, e.g. the BNG's WAN)
```

| File | What it does |
| --- | --- |
| `vmnet-dgram-relay.py` | vfkit sends frames as datagrams, and socket_vmnet speaks QEMU's length-prefixed stream. The relay binds `~/.local/share/vcpe-macos/en10.sock` and copies frames both ways. It reconnects if socket_vmnet restarts. |
| `bin/vfkit` | Podman's vfkit with one extra `--device virtio-net,unixSocketPath=…,mac=02:76:63:70:65:0a`. It adds the NIC only when starting a VM and only when the relay's socket exists. |
| `~/.config/containers/containers.conf` (not in the repo) | `[engine] helper_binaries_dir` lists `platform/macos/bin` first, then Homebrew's podman libexec, so Podman runs the wrapper. |
| In the machine: NetworkManager profile `vcpe-en10` | `enp0s2` up with IPv4 and IPv6 disabled, so the machine itself takes no address or lease on the wire. |

## Setting it up

1. Start the relay before the machine. It must outlive the machine, so run it
   in a terminal or a LaunchAgent:

   ```bash
   python3 -I platform/macos/vmnet-dgram-relay.py --vmnet /var/run/socket_vmnet.bridged.en10 --listen ~/.local/share/vcpe-macos/en10.sock
   ```

2. Point Podman at the wrapper by creating `~/.config/containers/containers.conf` with:

   ```toml
   [engine]
   helper_binaries_dir = ["/Users/stepherg/projects/vcpe/platform/macos/bin", "/opt/homebrew/opt/podman/libexec/podman", "/opt/homebrew/Cellar/podman/6.1.4/libexec/podman"]
   ```

3. Restart the machine: `podman machine stop && podman machine start`.
   Containers in it stop. `builder-20.04` (`unless-stopped`) doesn't come back
   by itself after a machine stop, so start it with `podman start builder-20.04`.

4. Once, in the machine, add the profile that keeps `enp0s2` up without an address:

   ```bash
   podman machine ssh sudo nmcli con add type ethernet con-name vcpe-en10 ifname enp0s2 ipv4.method disabled ipv6.method disabled connection.autoconnect-priority 100
   ```

Check: `ps -axo command | grep vfkit` shows two `virtio-net` devices, and the
relay logs `vfkit at …`.

## Using it from a manifest

Use vcpe's existing macvlan driver with `enp0s2` as the parent, as in
`manifests/dev/example-macvlan.yaml`:

```yaml
    - role: wan
      driver: macvlan
      driverOptions:
        parent: enp0s2
      ipamDriver: none
      ipv4:
        cidr: 10.42.0.0/24
        gateway: 10.42.0.254
        pool: { start: 10.42.0.2, end: 10.42.0.20 }
```

The rig's own ISP VM (`unity-os/tools/board/isp.py --iface en10`) serves DHCP
on the same wire. Stop it before a BNG serves DHCP there, or the board gets
offers from both.

## What was proven (2026-12-08)

With the BPI-R4 on Unity OS v407, its WAN at 10.42.0.2 on en10:

- **From a macvlan child of `enp0s2` (10.42.0.50):** pings reached the Mac's
  en10 (10.42.0.1), the ISP VM (10.42.0.254) and the board's WAN
  (02:62:70:69:72:34), all with 0 % loss.
- **Flood pings of full-size frames:** 5,000 to the board in 1.1 s (0.21 ms
  RTT) and 20,000 to the Mac in 1.4 s, all with 0 % loss.
- **Through Podman's own macvlan network:** a container on
  `podman network create -d macvlan -o parent=enp0s2` (10.42.0.51) pinged the
  board and the Mac. It needs `--cap-add NET_RAW` for ping.

**A vcpe BNG as the board's ISP** (`board-rig-en10.yaml`, deployment
`boardrig`), the same day:

- `isp.py` was stopped and `vcpe up` was run. The BNG (v0.3.7) put wan0 at
  10.42.0.254 on the macvlan, with its default route through mgmt.
- After `ctl reset`, the board took 10.42.0.2 from the BNG's dhcpd (the
  range is that one address, so the rig's tools still find the board there).
  It synced NTP to the BNG at stratum 3, the controller welcomed it, and v407
  confirmed.
- A client on the board's LAN (the Mac's en13) reached the internet through
  board → BNG → gvproxy. A 25 MB download ran at about 457 Mbit/s against the
  Mac's own 465, so the internet is the limit at that rate, not the relay.
- **Differences from `isp.py`:**
  - The board resolved no `controller.isp.test` at first, because the
    BNG's DNS lacked it. The BNG's `config.dns` now serves the zone (below).
  - The board has the real internet, where the ISP VM had none.
  - dhcpd6 and radvd log errors, because the manifest configures no IPv6.

**The rig ISP's lab in vcpe** (openspec `add-isp-lab`). `config.dns`
serves the `isp.test` zone and forwards `.test` to the web services' DNS.
`config.lab` adds the `bng-1-lab` sidecar in the BNG's namespace, with
iperf3, the degraded web services, the hotspot WAG, and diagnostics on the
Mac's 127.0.0.1:47901 for unity-os `tools/board/isp.py do …`. Results:

- After `ctl reset` the board leased 10.42.0.2 with `dns 10.42.0.254` and
  logged `controller.isp.test is 10.42.0.1`.
- iperf3 (unity-os `iperf-bound.py`): 941 Mbit/s up and 947 down through
  the board (gigabit LAN, so line rate), and 2.5 Gbit/s up and 3.5 down from
  the Mac's en10 itself. The relay is not the limit.
- Web faults through the board: s5 `refuse` gave a refused connect, s6
  `drop` a timeout, s7 `delay 200` a 413 ms handshake (netem works in the
  machine's kernel), and `dns s9.test nxdomain` gave NXDOMAIN through the
  BNG's resolver. `svc clear` removed each fault and the qdisc.
- `webfaults.py` from the LAN VM's dev1: 98 of 100 tracked. Both misses
  repeat against the old ISP VM too (an A/B the same day), so they are the
  board's, not vcpe's: "lossy out 40%" (a resent packet the board doesn't
  time, as unity-os board.md records) and "throttled 2 Mbit/s" (the
  board's answer watch on v407 reports a ~660 ms wait over the last
  39 KiB).
- The hotspot, with unity-os `tools/plans/bpi-r4-hotspot.toml` (lan1.40 in
  softGRE to 10.42.0.254, VLAN 102): the board's tunnel came up against the
  lab's WAG. `hot1` leased 10.99.0.118 with option 82. Before the terms,
  the API said `captive: true`, every name resolved to 10.99.0.1, HTTP
  anywhere was redirected to `/terms`, and TCP to 1.1.1.1:443 was dropped.
  After `POST /accept`, `captive: false`, 1.1.1.1:443 connected, and
  `http://1.1.1.1/` was answered by Cloudflare.
- Two fixes came from the rig. The portal binds 10.99.0.1:80, not the
  wildcard, because the BNG's apache holds :80 on its own addresses. wag.sh
  now deletes its /tmp logs at start: a restarted container's dnsmasq could
  not reopen the old ones.

An upload once ran at 0.4 Mbit/s. iperf3 3.12, the BNG image's version,
reads the `"reverse"` key's presence, not its value, so `iperf-bound.py`'s
`"reverse": false` made the server send too while the client never read.
unity-os's `iperf-bound.py` now sends the key only for `--reverse`.

A Podman upgrade can change vfkit's arguments or helper lookup. Check the
machine still starts with two NICs after one.
