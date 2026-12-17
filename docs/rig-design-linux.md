# Board rig on a Linux host (draft 0.1, 2026-12-17)

The second design: the same switched rig as [rig-design.md](rig-design.md),
with the Mac replaced by one Linux workstation. The workstation runs vcpe,
the Yocto/OpenWrt/Unity builds and the Wi-Fi 7 client stations. This
document covers only what changes. The switch, the slots, the VLAN plan,
the power strip, tag stacking and the test scenarios are as in the first
design, which it refers to by section (§). Status: on paper. Nothing is
bought, and no spikes run while the current integration effort is ongoing.

## 0. Decisions taken in this draft

| # | Decision | Alternative kept open | See |
| --- | --- | --- | --- |
| L-1 | One **Linux workstation** is the rig host and the build host. The Mac is no longer in the rig's data path | Keep the Mac design (rig-design.md) | § 1 |
| L-2 | **Intel desktop platform**: Core Ultra 9 285K class (8 P-cores + 16 E-cores), with built-in graphics so the x16 slot is free | AMD Ryzen 9 9950X class (16 cores); the BE200's AMD problems then push Wi-Fi to MediaTek only | § 3 |
| L-3 | **64 GB RAM** to start, two DIMMs, with room for 128 GB | 128 GB now, about $1,200–1,500 at today's DDR5 prices | § 3 |
| L-4 | The trunk is a **dual-port 10G SFP+ card** (Intel X710-DA2 class) on a direct-attach cable to the CRS328's `sfp-sfpplus1`. The internet is the board's own Ethernet port, cabled straight to the home router | Internet through the switch on VLAN 99, as in the Mac design | § 4 |
| L-5 | The host's own addresses on rig networks sit on **macvlan shims**, not on the VLAN devices themselves | Separate host NIC per VLAN | § 4 |
| L-6 | **Two Wi-Fi 7 stations inside the workstation**: an Intel BE200 and a MediaTek MT7925. Each radio is moved into its own network namespace, so its traffic can't take the host's Ethernet routes | Stations only on separate machines (the HP, the RPi4) | § 6 |
| L-7 | **Builds and rig share the CPU by core sets**: rig containers and stations on the P-cores, builds on the E-cores | Separate build machine | § 7 |

## 1. Why a Linux host

What the Mac design can't fix, however it's cabled:

- **The relay ceiling.** Every rig frame crosses socket_vmnet, the `vcpe
  relay` and vfkit: about 2.5 Gbit/s up and 3.5 down in total. The R4's 10G
  ports and several gigabit slots at once need a separate Linux traffic host
  anyway (Mac design § 8).
- **Fragile plumbing.** Stale socket_vmnet bridges after a replug, relay
  restarts that cut the Podman machine's NIC, and `--allow-disruptive`
  machine restarts whenever a NIC is added (`macosnet`).
- **No USB or PCIe passthrough** into the Podman machine. On the Mac, a Wi-Fi
  card or a serial adapter can only belong to macOS.
- **Builds run in a VM.** The RDK-B Yocto tree lives inside the Podman
  machine's `builder-20.04` container (ssh -p 2226), so it shares the
  machine's disk and CPUs with the rig.
- **The Mac's Wi-Fi is one client with macOS's limits** (Mac design § 15).

On Linux, vcpe's networks are plain kernel VLANs and macvlans on a real NIC,
at line rate, with nothing to relay. That is where vcpe already runs
natively.

## 2. The picture

```
   home router ── onboard 5G   (enp…, DHCP: internet, default route)
                     │
   ┌─────────────────┴──────── Linux workstation ─────────────────────────┐
   │ rootful Podman + vcpe                                                │
   │   rig0 (X710 port 0, MTU 9000) ── 10G DAC ── CRS328 sfp-sfpplus1     │
   │     rig0.110 → BNG s1 wan0 (macvlan)    shim s1 10.42.0.1 (host)     │
   │     rig0.120 → lan-lab s1, rig0.120.20/.30/.40 (the board's VLANs)   │
   │     rig0.210 → BNG s2 …                 shim s2 10.62.0.1            │
   │     rig0.10  → shim mgmt 10.40.0.1 (switch, power strip, console)    │
   │   rig1 (X710 port 1) ── spare 10G (second trunk or a direct peer)    │
   │   netns sta-intel:  BE200 phy  (Wi-Fi 7, 320 MHz)                    │
   │   netns sta-mtk:    MT7925 phy (Wi-Fi 7, MediaTek)                   │
   │   builds: builder-20.04 (Yocto), OpenWrt, unity-os on the E-cores    │
   │   controller.py, TFTP, netconsole, ctl.py, unity-iperf on the host   │
   └──────────────────────────────────────────────────────────────────────┘
                     │ trunk: every slot VLAN, mgmt
          MikroTik CRS328 (as in the Mac design: slots, stations, power strip, console Pi)
                     │
   Mac: an Apple Wi-Fi station and your desk machine; it reaches the rig over SSH
```

On GitHub the same picture is drawn from this block. Dotted lines aren't drawn for Wi-Fi: the netns radios, the stations and the iPhones join the boards' APs over the air.

```mermaid
flowchart TB
  home["Home router"]
  phones["iPhone 11s<br/>USB hub"]
  subgraph ws["Linux workstation · Core Ultra 9 285K"]
    direction TB
    rig["Rig · P-cores<br/>BNG, labs, shims"]
    build["Builds · E-cores<br/>Yocto, OpenWrt · 4 TB"]
    wifi["Wi-Fi 7 netns<br/>BE200, MT7925"]
  end
  home -- "onboard 5G" --> ws
  phones -- USB --> ws
  sw["MikroTik CRS328-24P-4S+RM<br/>same slots and VLANs as the Mac design"]
  ws -- "rig0 · 10G DAC · sfp-sfpplus1" --> sw
  subgraph slots["Board slots"]
    direction TB
    s1["Slot 1 · R4<br/>ether5–8, sfp2/3"]
    s2["Slot 2 · C7<br/>ether9/10"]
    s3["Slot 3 · OPi5+<br/>ether11/12"]
    s4["Slot 4 · reRouter CM4<br/>ether13/14"]
  end
  subgraph oob["Out of band and stations"]
    direction TB
    pwr["Power strip<br/>ether4 · 10.40.0.3"]
    con["Console Pi 3B+<br/>ether22 · 10.40.0.4"]
    sta["More stations · VLAN 11<br/>sta-pi4, sta-ts optional"]
  end
  sw --> slots
  sw --> oob
  slots ~~~ oob
```

## 3. The workstation

### Requirements

| | Minimum | Chosen (this draft) | Why |
| --- | --- | --- | --- |
| CPU | 16 cores / 24+ threads, current desktop generation | Intel Core Ultra 9 285K (8P + 16E, 24 threads) | Yocto scales with threads. The P/E split lets builds and rig tests share the machine (§ 7). Intel because the BE200 is unreliable on AMD |
| Graphics | Built into the CPU | 285K's own | Leaves the x16 slot for the 10G NIC |
| RAM | 64 GB DDR5 | 64 GB (2 × 32), upgradable to 128 | About 2 GB per build thread for C++/Rust links. 128 GB is the comfortable figure, but DDR5 is very expensive right now |
| OS disk | 1 TB NVMe | 1–2 TB NVMe | OS, containers, images, captures |
| Build disk | 2 TB NVMe | 4 TB NVMe, its own drive | Yocto build dirs plus shared downloads and sstate. Plan on roughly 500 GB per active Yocto build dir (an estimate, to check against the RDK tree's actual size) |
| Board | x16 slot (x8 electrical is enough), one more x1/x4 slot, 2+ M.2 M-key, onboard 2.5G+, M.2 E-key for Wi-Fi | MSI PRO Z890-A WIFI | Holds the X710, two Wi-Fi cards and two NVMe drives |
| Network | Onboard 1G/2.5G + one 10G SFP+ port | Onboard 5G + Intel X710-DA2 | Internet and trunk on separate NICs |
| Wi-Fi | One Wi-Fi 7 card | Intel BE200 + MediaTek MT7925 | Two vendors, two stations, and either can do monitor mode |
| Other | SD card reader; USB ports for serial adapters | USB 3 SD reader | Flashing board cards; consoles directly on the host if wanted |
| OS | Kernel 6.8+ with `8021q`, `macvlan`, `sch_netem`, `mac80211_hwsim`; rootful Podman with netavark | Ubuntu 24.04 with its HWE kernel (7.0 now) | The HWE kernel brings newer `iwlwifi`/`mt76` for multi-link and 6 GHz |

**About the onboard Wi-Fi:** Z890 boards differ. Gigabyte's Z890 Eagle
WIFI7, for one, lists MediaTek Wi-Fi drivers, not Intel's. Pick a board
whose onboard Wi-Fi 7 is one of the two wanted chips (MT7925 or BE200) and
add the other as a card. Check the PCI ID with `lspci -nn` when it arrives:
Intel support in `iwlwifi` varies by device ID.

### Build list

One build, with exact parts, chosen to fit together: the 10G card in the
CPU's x16 slot, the MediaTek card in a chipset slot, the board's own Intel
Wi-Fi 7 module, and no graphics card. Prices are US listings seen from mid
to late 2026, several undated; memory and SSD prices have moved a lot this
year. Check each before buying.

| # | Part | Exact model (part number) | Price seen | Notes |
| --- | --- | --- | --- | --- |
| 1 | CPU | Intel Core Ultra 9 285K, boxed (BX80768285K) | $500–557 (Best Buy $499.99, Newegg $529.99, Walmart $557); Intel list $599 | 8P + 16E. Not the F model: its graphics drive the display. No cooler in the box |
| 2 | Board | MSI PRO Z890-A WIFI | $190–230 (Newegg $189.99–199.99, Best Buy $229.99) | PCIe 5.0 x16 from the CPU, two PCIe 4.0 x4 from the chipset, onboard 5G LAN, an Intel Wi-Fi 7 module in its M.2 E-key slot, four DDR5 slots (256 GB max) |
| 3 | Memory | Crucial Pro 64 GB kit, 2 × 32 GB DDR5-5600 CL46 (CP2K32G56C46U5) | $209–310 (Target $209, Newegg $310), both undated; 64 GB DDR5 kits averaged over $800 early in 2026 | For 128 GB later, replace it with a 2 × 64 GB kit, not four DIMMs, which run slower. Example: G.Skill Trident Z5 Neo 2 × 64 GB DDR5-6000 CL36, $1,180 at Newegg |
| 4 | OS disk | Samsung 990 PRO 2 TB (MZ-V9P2T0B/AM) | $390–400 (Amazon $389.99 in Oct 2026, Best Buy $399.99) | M.2 slot 1 |
| 5 | Build disk | Samsung 990 PRO 4 TB (MZ-V9P4T0B/AM) | ~$800 (Amazon, Oct–Nov 2026); Samsung lists $999.99 | 2,400 TBW endurance for repeated builds. Cheaper: Team Group T-Force Cardea A440 4 TB, $306 at Newegg (undated) |
| 6 | 10G card | Intel Ethernet Converged Network Adapter X710-DA2 (X710DA2) | $243–396 at CDW; Intel guidance $242–251 | PCIe 3.0 x8 in the x16 slot. Buy Intel retail from a known reseller: listings run up to $850+, and fakes are common |
| 7 | Trunk cable | Intel Ethernet SFP+ Twinaxial Cable, 3 m (XDACBL3M) | not priced | The X710 disables a port with a module it doesn't qualify, so use an Intel-coded DAC. The CRS328 takes any. A 3 m MikroTik XS+DA0003 ($39–63) works only if the X710 accepts it (spike L7) |
| 8 | Wi-Fi 7, Intel | The board's own module | included | Check which it is with `lspci -nn` (spike L6). A BE200 is the goal. A BE201 (CNVi) has mixed Linux reports: missing firmware on Ubuntu 24.04 and kernel regressions. If it fails, fit a BE200 M.2 2230 (~$20–27), after checking in the manual that the slot takes PCIe modules |
| 9 | Wi-Fi 7, MediaTek | An MT7925 (AMD RZ717) PCIe x1 card whose listing names Linux | $66–75 (Newegg MT7925 cards listed for Linux) | In a chipset x4 slot, driver `mt7925e` (kernel 6.7+). Avoid listings that rule out Linux, such as Fenvi's FV-BE5400Pro. Alternative: an RZ717 M.2 2230 module on an E-key-to-PCIe adapter with antennas |
| 10 | Cooler | Noctua NH-D15 G2, standard version (not LBC) | $150–180 (list $149.90, Newegg $179.95) | The standard version is the one for LGA1851. 168 mm tall |
| 11 | Power supply | Corsair RM850x (2024), ATX 3.1 (CP-9020270-NA) | $140 (Corsair store) | 850 W leaves plenty of room: no graphics card, and the CPU peaks around 250 W |
| 12 | Case | Fractal Design Define 7, black solid (FD-C-DEF7A-01) | $195 (Newegg $194.99) | Quiet panels for a bench that runs builds, ATX, and room for the cooler |

**Total: about $3,000–3,850** for parts 1–12 with 64 GB. The build disk
and memory are the swing items: the Cardea A440 saves about $500, and
128 GB adds about $900.

Not included: a USB 3 SD card reader, a keyboard and a display for setup
(the board's own outputs).

## 4. Network on the host

### Ports

| Host port | Cable | Role |
| --- | --- | --- |
| Onboard 5G | Home router | Internet and default route. Not on the switch, so the rig never touches it (no VLAN 99 needed) |
| `rig0` (X710 port 0) | 10G DAC → CRS328 `sfp-sfpplus1` | The trunk: every slot VLAN, mgmt (10), stations (11) |
| `rig1` (X710 port 1) | spare | A second trunk for more bandwidth, or a direct 10G peer for the R4's SFP+ |

Name the X710's ports `rig0`/`rig1` by MAC with a systemd `.link` file, so
manifests read the same on any machine.

### VLAN devices

Each slot network is a VLAN device on the trunk, and a board's own VLANs
are a VLAN inside it (tag stacking, Mac design § 4):

```
rig0.110        slot 1 WAN
rig0.120        slot 1 LAN (outer tag 120)
rig0.120.20     the board's own VLAN 20 inside 120   (also .30, .40)
rig0.210 …      slot 2, and so on
rig0.10         mgmt
rig0.11         station control
```

- Linux supports VLAN-in-VLAN natively, so the Mac design's spike S7 (two-
  level parents in `macosnet`) doesn't apply. Only the device creation does
  (below).
- **MTU:** set `rig0` to 9000, and the CRS328's sfp1 `l2mtu` to match. A
  full-size double-tagged frame (1526 bytes) then passes with room to spare,
  which removes the Mac design's spike S2.
- **Who creates them:** at first, systemd-networkd `.netdev`/`.network` files
  generated from the port map. Later, a small Linux counterpart to
  `macosnet` in vcpe creates every VLAN parent a manifest names, so `vcpe
  up` alone is enough again (openspec change, spike L1).

### The host's own addresses (macvlan shims)

A macvlan child can't talk to its parent's own address. If the host put
10.42.0.1 on `rig0.110`, the BNG container on a macvlan of `rig0.110` could
never reach it. So the host takes its address on a macvlan of its own, a
shim, beside the containers:

| Shim | On | Address | Used for |
| --- | --- | --- | --- |
| `sh-mgmt` | `rig0.10` | 10.40.0.1/24 | The switch (REST, SSH), the power strip, the console Pi |
| `sh-sta` | `rig0.11` | 10.41.0.1/24 | SSH to external stations (HP, RPi4) |
| `sh-s1` | `rig0.110` | 10.42.0.1/24 | Slot 1: controller, TFTP, unity-iperf, netconsole: today's address, so the unity-os tools and banks work unchanged |
| `sh-s2` | `rig0.210` | 10.62.0.1/24 | Slot 2, the same services |
| `sh-s1-lan` (focus) | `rig0.120` | DHCP from the board, no default route | The focus slot's LAN: `curl --interface`, the web UI, ssh 192.168.1.1. One at a time, as in the Mac design |

The board reaches the host by its WAN, as it reaches the Mac today. On the
LAN side, the focus shim replaces the Mac's `rig-sN-lan` interfaces. With
no default route, a board's router never becomes the host's route out.

### The rest of the switch

The CRS328 configuration from the Mac design carries over with three
changes:
- `ether1` (the Mac's D1) is replaced by `sfp-sfpplus1` (the DAC).
- `ether2` (the Mac's D2) and `ether3` (home router) are freed, along with
  VLAN 99.
- `ether2` can stay as the Mac's port on VLAN 11, if the Mac is driven as a
  station.

## 5. vcpe on Linux

What carries over unchanged: the manifests' services (BNG, lan-lab,
webpa, webconfig), the lab sidecar, tag stacking and the deployment per
slot.

What changes:
- **Parents:** `en10.110` becomes `rig0.110` (generated from the Rig file
  in phase 3; edited by hand before that).
- **No `macosnet`:** no socket_vmnet, relays, vfkit wrapper or machine
  restarts. vcpe's Linux host-network commands run on the host as root, not
  through the Podman machine.
- **Rootful Podman is required**: macvlan on physical NICs, and vcpe's docs
  require rootful Podman and root for wireless attachments on Linux.
- **hwsim:** the simulated-radio manifests (`unity-openwrt.yaml`,
  `wireless.yaml`, mesh-roaming) need the host's `mac80211_hwsim` module and
  vcpe's `vcpe-hwsim` helper, which today ships in the Podman machine image
  (`/usr/libexec/vcpe/vcpe-hwsim`). Installing the helper on a bare host is a
  packaging gap to close (spike L3).
- **Control ports** (lan-lab 479*s*0, isp-lab 479*s*1) are published on the
  host's 127.0.0.1, as on the Mac.
- **Mgmt network NAT:** the BNG's mgmt bridge reaches the internet through
  the host's onboard NIC (Podman's masquerade), where on the Mac it went
  through gvproxy.

## 6. Wi-Fi 7 stations in the workstation

### Two cards, two namespaces

| Station | Card | Strengths |
| --- | --- | --- |
| `sta-intel` | Intel BE200 (M.2 E-key or PCIe x1 kit) | 2×2, 320 MHz on 6 GHz, Intel's client behaviour |
| `sta-mtk` | MediaTek MT7925 (onboard or PCIe x1 kit) | Wi-Fi 7 from a second vendor; `mt76` monitor mode for captures |

**Each radio lives in its own network namespace** (`iw phy phyN set netns
name sta-intel`), or in a container that vcpe starts, the way it already
attaches hwsim radios to containers. That matters: the host has a route to
every slot WAN (its shims), so a station in the host's own namespace would
send "Wi-Fi" test traffic straight out of `rig0`. Inside its namespace the
station has only its Wi-Fi lease, so iperf to 10.42.0.254 has to cross the
AP, the board and its WAN.

The same verbs as the Mac design's `rig-sta` (§ 15) apply, run with `ip
netns exec` instead of SSH. In the Rig file:

```yaml
  stations:
    - { name: sta-intel, kind: local, phy: be200, netns: sta-intel }
    - { name: sta-mtk,   kind: local, phy: mt7925, netns: sta-mtk }
    - { name: mac,       kind: macos, address: 10.41.0.20 }      # optional, over SSH
    - { name: sta-pi4,   kind: linux, address: 10.41.0.12 }      # optional
    - { name: iph-1,     kind: ios, control: usb }               # an iPhone 11, on the workstation's USB
```

### Placement and RF

- The workstation's antennas sit 1–3 m from the boards: close enough for
  top rates, and far enough not to overload the receivers.
- Two stations in one box are fine for most tests, but they hear each other
  and every board. RF isolation between slots stays an open question (Mac
  design § 12).
- **Other stations stay useful:** the Mac (Apple's client), the RPi4 and the
  Pi 3B+ (Wi-Fi 5, 1×1), the HP with its own card, the iPhone 11s, and
  phones. With two stations inside the workstation, the HP becomes optional.
- **The iPhone 11s** (Mac design § 15, "iPhone 11 stations") move to a
  powered USB hub on the workstation. `usbmuxd` and `pymobiledevice3` run
  on Linux, so syslog, reboots, the USB port forward to `rig-sta-ios`, and
  profile installs (`pymobiledevice3 profile install`, silent on supervised
  phones) all work from here. On iOS 17 and later, the developer services
  go through a tunnel that `pymobiledevice3` sets up as root
  (`remote tunneld`). The Mac is still needed to supervise the phones in
  Apple Configurator, to build and install `rig-sta-ios` with Xcode, and to
  run XCUITest flows.

## 7. Builds on the same machine

- **What moves here:** the RDK-B Yocto tree (kept in its `builder-20.04`
  container, since Kirkstone wants that host userland), the OpenWrt source
  trees (BPI-R4 and ath79), the unity-os and Unity builds, and
  meta-unity's unityd.
- **Storage:** the 4 TB build disk at `/srv/build` (ext4 or xfs, `noatime`),
  with Yocto's `DL_DIR` and `SSTATE_DIR` shared across build dirs.
- **CPU sharing:** a Yocto build can take every core for an hour, and a
  loaded host makes throughput tests lie. So split the 285K by core type
  with cgroup cpusets (systemd slices):
  - **P-cores (8):** the rig. vcpe's containers, the stations, the
    controller, iperf.
  - **E-cores (16):** builds. `builder-20.04` and the OpenWrt/Rust builds,
    with `BB_NUMBER_THREADS` and `PARALLEL_MAKE` sized to 16.

  Spike L4 checks that iperf still runs at line rate during a full build.
- **Memory:** 16 build threads at about 2 GB each fit in 64 GB beside the
  rig. 128 GB lets builds use all 24 threads when no tests run.

## 8. Consoles, cards and recovery

- **Serial consoles** can plug straight into the workstation (USB-serial is
  fine here; the no-dongles rule was about the Mac's Ethernet), or stay on
  the Pi 3B+ console server. Recommendation: keep the Pi. Its consoles
  survive a workstation reboot or a build that takes the host down.
- **SD cards:** a USB 3 card reader on the workstation replaces the Mac's
  disk4 workflow (`flash-sd.sh`, the card-loaders `dd` steps).
- **Netconsole, TFTP and the controller** run on the host on `sh-s1`.
  Binding TFTP's port 69 needs root or `CAP_NET_BIND_SERVICE`.
- **macOS-only tools** stay with the Mac or get Linux versions:
  `wifi-measure.py` (airportd logs, `networksetup`) and `wifi-mac.swift`.
  The Linux stations use `iw` and `wpa_supplicant` instead.

## 9. Moving from the Mac design

Either design can come first: the switch, power strip, slots and stations
are the same. From a running Mac rig:

1. **Build and burn in the workstation** off the rig: install the OS and
   Podman, build vcpe, and run `go test ./...` and the release gate.
2. **Move the builds first.** Export `builder-20.04` and the trees from the
   Podman machine and check that `bitbake unity-image` and the OpenWrt
   builds reproduce. The rig doesn't depend on this, so it's a safe first
   step.
3. **Prepare the host network:** create the VLAN devices and shims, name
   the X710's ports, set MTU 9000, and run the DAC to `sfp-sfpplus1`.
4. **Cut over one slot.** `vcpe down` on the Mac, change slot 1's manifest
   parents to `rig0.*`, then `vcpe up` on the workstation. Move the switch's
   trunk membership from `ether1` to `sfp-sfpplus1` (one RouterOS script),
   then run the parity checks from the Mac design's runbook (§ 13 step 6).
5. **Move the host services:** controller.py, TFTP, netconsole, unity-iperf.
   Each slot keeps its 10.4x/10.6x addresses, now on shims.
6. **Retire the Mac's rig role:** remove its socket_vmnet daemon and vcpe
   relays (your sudo and OK), and free `ether1`–`ether3`. The Mac stays a Wi-Fi
   station and your desk machine.

Rollback at any step: the switch's trunk goes back to `ether1` and the Mac
deployment comes back up.

## 10. The two designs side by side

| | Mac design | Linux design |
| --- | --- | --- |
| Rig data path | socket_vmnet → relay → vfkit, ~2.5–3.5 Gbit/s total | Kernel macvlan on a 10G NIC, line rate |
| Adapters | 2 USB (trunk + host link) | 10G card + onboard port, no USB |
| 10G (R4 SFP+) | Needs a separate Linux traffic host | The host is the 10G peer |
| Builds | In the Podman machine's container | Native Podman, own 4 TB disk, E-cores |
| Wi-Fi 7 clients | Mac (Apple) + external stations | Two internal stations (Intel, MediaTek) + the Mac and external stations |
| Fragility | Stale bridges, machine restarts on new NICs | Host network config to maintain (networkd or vcpe) |
| New vcpe work | Two-level VLAN parents in `macosnet` (S7) | A Linux VLAN-parent creator (L1), hwsim helper packaging (L3) |
| Cost beyond the shared rig | ~$0 (adapters exist) | ~$3,000–3,850 for the whole workstation (64 GB) |

## 11. Spikes

Linux-specific, in addition to the Mac design's S3 (line rate), S5 (U-Boot
behind the switch), S6 (switch offload and REST) and S8 (power strip). S1,
S2, S4 and S7 don't apply on this host.

| # | Question | How |
| --- | --- | --- |
| L1 | Can vcpe create every VLAN parent a manifest names (`rig0.120.20`) on Linux, with networkd as the interim? | A unit test plus a bench run; openspec change |
| L2 | Do the macvlan shims give the host and the containers two-way reach on every slot network, while the board still reaches 10.42.0.1? | Ping the BNG from `sh-s1`, a bank push through the controller |
| L3 | Does `vcpe-hwsim` install and run on a bare Ubuntu host, so the wireless manifests work outside the Podman machine? | `vcpe up` with `unity-openwrt.yaml` |
| L4 | Does iperf through a board stay at line rate during a full Yocto build pinned to the E-cores? | Build + `iperf-bound` at once, both directions |
| L5 | Do the BE200 and MT7925 do 6 GHz, 320 MHz (BE200) and multi-link on the HWE kernel, each inside its own namespace? | `iw phy … set netns`; join the R4's 6 GHz BSS from each |
| L6 | Which onboard Wi-Fi does the chosen board have, and does it match a wanted chip? | `lspci -nn` against the `iwlwifi`/`mt76` device IDs |
| L7 | Does the X710 accept the DAC on both ports at 10G? | `ethtool -m rig0`, `dmesg` for an unsupported-module warning, then link and iperf |

## 12. Open questions

- Intel or AMD? AMD gives 16 full cores but no BE200. Intel gives the
  P/E split that § 7 relies on.
- 64 GB now and 128 GB when DDR5 prices fall, or 128 GB now?
- Does the workstation also become your daily Linux desktop, or stay a
  headless bench machine? That decides its GPU, noise and placement.
- Where do Claude Code sessions run: on the workstation itself, or on the
  Mac over SSH?
- What happens to the HP workstation: an extra station, or retired?
- Is a second 10G trunk (`rig1`) worth configuring, or does it stay a
  direct peer for the R4's SFP+?
