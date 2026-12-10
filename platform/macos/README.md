# Physical Ethernet ports for the Podman machine (macOS)

On macOS the Podman machine (applehv, run by vfkit) has one NIC, `enp0s1`,
on gvproxy's user-mode network. Nothing on it reaches a cable: a macvlan on
`enp0s1` talks only to gvproxy. The machine can't take a USB Ethernet adapter
either. Virtualization.framework passes no USB devices through to the guest,
and its bridged attachment needs an Apple entitlement vfkit lacks.

`vcpe up` gives the machine a NIC on each Mac adapter that the manifest's
macvlan or ipvlan networks name as `parent` (openspec `add-macos-adapters`,
package `controlplane/internal/macosnet`). The manifest names the adapter as
the Mac does, `en13`, or `en13.40` for a VLAN on it, and the NIC has the
same name in the machine, so the same `parent` reads the same on Linux.
Parents that are not Mac adapters (`enp0s1`) are left alone.

```
board's WAN jack ── en10 ── socket_vmnet (vmnet bridged, root)
    ── vcpe relay (launchd agent, you) ── vfkit virtio-net ── en10 in the machine
    ── macvlan children (the BNG's wan0)
board's LAN jack ── en13 ── socket_vmnet ── vcpe relay ── en13
    ── macvlan children (the LAN's lan0), and on en13.20/.30/.40 its VLAN ports
```

Why a relay: Virtualization.framework passes no USB devices through and
its bridged attachment needs an entitlement vfkit lacks, so the NIC is a
datagram socket. socket_vmnet bridges the adapter as root but speaks a
length-prefixed stream; `vcpe relay` moves frames between the two.

## Setting it up

Once per adapter, as root: install its socket_vmnet bridge
(`brew install socket_vmnet` first).

```bash
sudo platform/macos/install-socket-vmnet.sh en10 en13
```

Then just `vcpe up`. If an adapter has no bridge, `vcpe up` stops and
prints that command. What `vcpe up` does, as you:

| What | Where |
| --- | --- |
| A relay per adapter, as a launchd agent (`dev.vcpe.relay.enN`, KeepAlive, `ProcessType` Interactive) running this vcpe's `relay --adapter enN` | `~/Library/LaunchAgents/dev.vcpe.relay.enN.plist`; socket, status and log in `~/.local/share/vcpe-macos/enN.{sock,status,log}` |
| The vfkit wrapper: Podman's vfkit plus a `virtio-net,unixSocketPath=…,mac=02:76:63:70:65:NN` device per listed adapter whose relay socket exists, added at boot | `~/.local/share/vcpe-macos/bin/vfkit`, reading `~/.local/share/vcpe-macos/adapters` (only ever added to: another deployment may use an adapter) |
| `helper_binaries_dir` with the wrapper's directory first | `~/.config/containers/containers.conf` (one line changed or added) |
| In the machine: the NIC named after its adapter by its MAC, and NetworkManager profiles `vcpe-enN` and `vcpe-enN.V` with no IPv4 or IPv6 | `/etc/systemd/network/10-vcpe-enN.link`; NM, via `podman machine ssh sudo -n` |

vfkit adds NICs only when it boots the VM, and a relay that restarts
under a running VM cuts its NIC off (vfkit connected to the old socket).
So when the machine lacks a NIC, or a relay started after the VM, `vcpe up`
stops and says so. With `--allow-disruptive` it restarts the machine, starts
again the containers that were running, and carries on. A second `up` with
nothing new leaves the relays and the machine alone.

A network made on an old parent keeps it: when a manifest's parent
changes, take the deployment down first so its networks are made again.

## Using it from a manifest

`manifests/dev/board-rig.yaml` (deployment `boardrig`) is the whole board rig: the BNG
with its zone and lab as the ISP on `en10`, and the LAN on `en13`:

```yaml
    - role: wan
      driver: macvlan
      driverOptions:
        parent: en10
      ipamDriver: none
      ipv4:
        cidr: 10.42.0.0/24
        gateway: 10.42.0.254
        pool: { start: 10.42.0.2, end: 10.42.0.2 }
```

It replaces unity-os's rig VMs on the same wires. Stop `tools/board/isp.py`
(en10) and `tools/board/lan.py` (en13) before `vcpe up`, or the board gets
two DHCP servers on its WAN, and two sets of the same devices on its LAN.

## What was proven (2026-12-08)

With the BPI-R4 on Unity OS v407, its WAN at 10.42.0.2 on en10:

- **From a macvlan child of `enp0s2` (the en10 NIC's name then; 10.42.0.50):** pings reached the Mac's
  en10 (10.42.0.1), the ISP VM (10.42.0.254) and the board's WAN
  (02:62:70:69:72:34), all with 0 % loss.
- **Flood pings of full-size frames:** 5,000 to the board in 1.1 s (0.21 ms
  RTT) and 20,000 to the Mac in 1.4 s, all with 0 % loss.
- **Through Podman's own macvlan network:** a container on
  `podman network create -d macvlan -o parent=enp0s2` (10.42.0.51) pinged the
  board and the Mac. It needs `--cap-add NET_RAW` for ping.

**A vcpe BNG as the board's ISP** (`manifests/dev/board-rig.yaml`, then `platform/macos/board-rig-en10.yaml`; deployment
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

**The rig's LAN in vcpe** (openspec `add-lan-lab`). The `lan` service is
a privileged generic container running `services/lan-lab`, unity-os's LAN
VM's scripts on Alpine 3.20 with its tools. Its four ports are
`addressing: none` interfaces on the `lan`, `lan20`, `lan30` and `lan40`
macvlan networks. Inside it, `dev1…dev8` are namespaces with macvlans on
the untagged port, and `gst1`, `iot1` and `hot1` are on the VLAN ports. Its
control port is published on the Mac's 127.0.0.1:47900, so unity-os's
`tools/board/lan.py do …` drives it unchanged. On the R4, the same day:

- The eight devices leased 192.168.1.101-108 from the board, as the VM's
  did. `ntp dev1` was answered by the board (stratum 4), and the LAN path to
  the board measured 0.53 ms average, 0.83 ms worst, over 300 pings.
- iperf3 from `dev1` through the board, over both relays: 940 Mbit/s up and
  941 down.
- `webfaults.py`: 97 of 100 tracked. The throttled miss is the board's
  (above), and "lossy back 40%" is the miss unity-os board.md records. The
  third, a healthy handshake (device 4.0 ms, board 0.8), was a one-off: 16
  healthy handshakes in four reruns were all tracked, 2.2-2.7 ms against
  0.5-0.6, the gap the VM showed.
- The hotspot through the LAN's `hot1` on VLAN 40: leased 10.99.0.118,
  walled, redirected to `/terms`, then out to 1.1.1.1 after accepting.
- After `vcpe down` and one `vcpe up`, the BNG, its lab and the LAN all
  came up. The lab used to need a second `up`: a first deploy names only
  the new replicas to compose up, and now their companions too (a service
  sharing one's namespace or depending on it).

Things to know about generic containers learnt here:

- Their interfaces arrive as `eth0…` in no set order. The manifest's
  `device` names are only in the environment, beside each interface's
  pinned MAC, so `lan-lab` finds its ports by MAC. Renaming them would break
  Podman's teardown.
- A Podman-managed interface marked `defaultRoute` gets no default route
  from the entrypoint. `lan-lab` adds one, which the control port's
  forward from gvproxy (192.168.127.1) is answered through.

**vcpe up sets the adapters up** (openspec `add-macos-adapters`), the same
day. With the rig on the Python relays and the hand-made wrapper and NICs
(`vcpe-en10`, `vcpe-en13`), `vcpe down`, the relays stopped, and:

- `vcpe up` refused, changing nothing: the machine had no `en10` or `en13`
  NIC.
- `vcpe up --allow-disruptive` (27 s): containers.conf pointed at the
  wrapper, both relay agents started, the machine's `.link` files and
  profiles renamed to `en10`, `en13`, `en13.20/.30/.40`, the machine
  restarted, `builder-20.04` started again, and the deployment came up.
- A second `vcpe up` (2 s) kept the relays' processes and the machine.
- dev1-8 leased 192.168.1.101-108 from the board; iperf3 from `dev1`
  through the board, over both Go relays: 940 Mbit/s up, 941 down (the
  Python relays: 940 and 941).
- `launchctl kickstart -k` of en13's relay: the next `vcpe up` refused
  ("en13's relay started after the machine, so its NIC is cut off"); with
  `--allow-disruptive` it restarted the machine, started the 4 containers
  again, and dev1 ran 938 Mbit/s.

The earlier results below name the NICs as they were then (`enp0s2`, then
`vcpe-en10`, `vcpe-en13`).

A Podman upgrade can change vfkit's arguments or helper lookup. Check the
machine still starts with all its NICs after one.
