# Board rig: a switched design (draft 0.3, 2026-12-17)

A rig for bring-up, integration and testing of Unity OS, OpenWrt and RDK-B
images on real boards, with vCPE as the network around them. Status: draft
for discussion. Nothing here is built yet, unless it says *exists*.

A second design, [rig-design-linux.md](rig-design-linux.md), keeps this switch
and these slots but replaces the Mac with a Linux workstation that also does
the builds and hosts two Wi-Fi 7 stations.

## 0. Decisions taken in this draft

These are defaults chosen to make the rest concrete. Each one can be
overturned, and the section it points to lists the alternatives.

| # | Decision | Alternative kept open | See |
| --- | --- | --- | --- |
| D-1 | Two Mac adapters: the **trunk** (D1, to the Podman machine only) and the **host link** (D2, internet + host VLANs) | Host VLANs on D1 too, so D2 is the internet only | § 2 |
| D-2 | The switch is a **MikroTik CRS328-24P-4S+RM** (24× 1G PoE+, 4× 10G SFP+, RouterOS v7) | CRS326-24G-2S+RM (2× SFP+, no PoE); TP-Link TL-SG3428X; a smart switch as the budget fallback | § 5 |
| D-3 | Each board's LAN is **QinQ by tag stacking**: the switch pushes an outer 802.1Q tag *s*20 on that port, so the board's own VLANs 20/30/40 stay stock and stay inside their slot | 802.1ad provider bridge; unique tags per slot; VLANs that follow the focus | § 4 |
| D-4 | Host-side services (controller, TFTP, unity-iperf, netconsole) **stay on the Mac host**, with one address per slot WAN on D2 | Move them into each slot's deployment | § 12 |
| D-5 | Slot 1 (R4) **keeps today's addresses**; new slots use 10.6*s*.0.0/24 | Renumber slot 1 once the tools take `--slot` | § 3 |
| D-6 | The switch's configuration is a **RouterOS script checked into the repo**, applied by hand in phases 1–2; in phase 3, vcpe reconciles the switch from a `Rig` file over the REST API | A separate rig tool, not in vcpe | § 9, § 13 |
| D-7 | Board power goes through a **managed power strip**, one switched outlet per slot (Digital Loggers Web Power Switch Pro class: 8 outlets, Ethernet, REST API). PoE only powers the helper Pis | PoE to 12 V splitters for small boards; a switched rack PDU; a consumer smart strip | § 7 |
| D-8 | Wi-Fi testing uses **several client stations**: the Mac (Apple), the HP workstation with an Intel BE200 (Wi-Fi 7, 320 MHz), an RPi4 (Wi-Fi 5, later an MT7925 USB stick), and spare iPhone 11s (Wi-Fi 6, iOS). Each is controlled out of band (Ethernet on a stations VLAN, or USB for the iPhones); test traffic goes over Wi-Fi only | A second R4 as a client (rejected: AP silicon, and the same chip as the AP); USB Wi-Fi on the Mac (no macOS drivers) | § 15 |

## 1. Why change

Today each board wire goes to its own USB Ethernet adapter on the Mac:

| Adapter | Today's job |
| --- | --- |
| en10 (AX88179B) | R4 `wan` → BNG (vcpe `boardrig`), Mac at 10.42.0.1 |
| en13 (AX88179B) | R4 `lan1` → lan-lab (dev1–8, VLANs 20/30/40) |
| en14 (AX88179B) | Archer C7 LAN (10.45.0.x) |
| en12 (AX88179B) | the Mac's internet (home router) |
| en0 (Wi-Fi) | test Wi-Fi client |

What that costs:

- One adapter per board port, so every new board or port means another
  dongle and another socket_vmnet daemon, relay and Podman-machine NIC.
  Adding a NIC restarts the machine (`--allow-disruptive`).
- When you replug a dongle, its socket_vmnet bridge goes stale. The fix is a
  kickstart plus a restart of the relay or VM, which has happened many times
  in the R4 notes.
- Re-cabling is physical. Chaining boards, such as the C7's WAN on the R4's
  LAN, means moving cables by hand.
- When a board wedges (the C7 after a failed kexec, the R4's BE14), the only
  way out is for someone to pull its power.

## 2. The idea in one picture

The Mac keeps **two adapters**, and a managed switch does all the fan-out.
Every board port becomes a switch port on its own VLAN, and both Mac links
are trunks.

```
                 ┌──────────────────────── Mac ──────────────────────────┐
                 │  Podman machine (vfkit)                               │
                 │   └ NIC "en10" ── vcpe relay ── socket_vmnet ── D1 ───┼──┐ trunk: all slot VLANs
                 │      en10.110         slot-1 WAN  → BNG s1            │  │ (1G now, 10G SFP+ later)
                 │      en10.120         slot-1 LAN  → lan-lab s1        │  │
                 │      en10.120.20/30/40  slot-1 guest/IoT/hotspot      │  │
                 │      en10.210         slot-2 WAN  → BNG s2   …        │  │
                 │  macOS host                                           │  │
                 │   D2 untagged: home LAN (default route, internet)     │  │
                 │   D2.10  rig mgmt  10.40.0.1                          ├──┤ trunk: 99 untagged,
                 │   D2.110 slot-1 WAN host addr 10.42.0.1 (ctl, TFTP,   │  │ 10/110/210/… tagged
                 │          controller, unity-iperf, netconsole)         │  │
                 │   en0 Wi-Fi: test client (unchanged)                  │  │
                 └───────────────────────────────────────────────────────┘  │
   home router ── ether3 (access 99) ─┐                                     │
                                      ▼                                     ▼
          ┌───────────── MikroTik CRS328-24P-4S+RM (RouterOS v7) ───────────────────┐
          │ ether1 D1   ether2 D2   ether3 home   ether4 mgmt (power strip)         │
          │ slot 1 (R4):   ether5 wan→110  ether6 lan1→120 (tag stack)              │
          │                ether7 lan3→130 ether8 lan2→9xx  sfp2/sfp3 R4 10G        │
          │ slot 2 (C7):   ether9 wan→210  ether10 lan→220 (tag stack)              │
          │ slot 3 (OPi5+): ether11→310  ether12→320    slot 4 (CM4): ether13/14   │
          │ sfp1: D1 at 10G (later)   sfp4: Linux traffic host (later)              │
          └─────────────────────────────────────────────────────────────────────────┘
   mgmt VLAN 10: the switch itself (10.40.0.2), the power strip (.3), the console Pi (.4)
   power strip: one switched outlet per board; the switch, Mac and console Pi on unswitched power
```

On GitHub the same picture is drawn from this block. Dotted lines aren't drawn for Wi-Fi: en0, the stations and the iPhones join the boards' APs over the air.

```mermaid
flowchart TB
  phones["iPhone 11s<br/>USB hub"]
  subgraph mac["Mac"]
    direction TB
    vm["Podman machine<br/>BNG + labs per slot"]
    relay["Relays<br/>socket_vmnet, vfkit"]
    en0["Wi-Fi en0<br/>Apple N1, Wi-Fi 7"]
  end
  phones -- USB --> mac
  sw["MikroTik CRS328-24P-4S+RM<br/>slot VLANs, tag stacking, PoE"]
  mac -- "D1 · en10 trunk · ether1" --> sw
  mac -- "D2 · en12 host link · ether2" --> sw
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
    home["Home router<br/>ether3 · VLAN 99"]
    sta["Stations · VLAN 11<br/>sta-ts BE200, sta-pi4"]
  end
  sw --> slots
  sw --> oob
  slots ~~~ oob
```

The two adapters:

- **D1, the rig trunk: Mac → Podman machine, only.** It is the one
  socket_vmnet bridge and the one relay. In the machine it is a single NIC,
  and every slot network is a VLAN on it (`parent: en10.110`). vcpe already
  uses this pattern: boardrig's `en13.20/.30/.40` parents are VLANs on one
  relayed NIC.
- **D2, the host link: the macOS host itself.** Untagged, it is the home
  network, so the Mac's internet and default route never touch the rig.
  Tagged, it carries the VLANs where the Mac host needs an address: rig
  mgmt, and each slot's WAN for the controller, TFTP, netconsole and
  unity-iperf. The host's VLAN interfaces are kept off D1 on purpose. A
  socket_vmnet kickstart or relay restart then never takes the host's
  addresses or the internet with it.

Phase 1 needs no new adapters. en10 becomes D1 (into ether1 at 1G) and
en12 becomes D2, and en13 and en14 are retired. A 10G D1 later moves to
`sfp-sfpplus1` with no other change (§ 8).

## 3. Slots

A **slot** is one board position: a set of switch ports, a VLAN block, an
address block, one vcpe deployment, and optionally a power outlet and a
console port. Boards move between slots by re-plugging at the switch. The
Mac is never re-cabled.

| Slot | Board (today) | Ports used | Notes |
| --- | --- | --- | --- |
| 1 | BPI-R4 + BE14 | wan, lan1, lan3 (mgmt for the RDK image), lan2 (link VLAN), the 2× SFP+ | eMMC banks + SD loader; netconsole on WAN |
| 2 | Archer C7 v5 | WAN, LAN | kexec boots; no UART today; needs power cycles after failed kexecs (§ 7) |
| 3 | Orange Pi 5 Plus | 2× 2.5G (they link at 1G: the CRS328 has no 2.5G copper) | unity-os's original rig board |
| 4 | Seeed reRouter CM4 (CM4 102032: wireless, 2 GB, 32 GB eMMC; check the RAM) | 2× 1G: WAN on the CM4's own PHY, LAN on a LAN7800 USB 3 bridge | was on en14. Sold with OpenWrt; a cheap second aarch64 router target. 5 V / 3 A USB-C, on the power strip. No PCIe slot (the CM4's lane feeds USB 3) |
| 5–6 | spare | ether15–18, ether21 | Or extra WANs for failover tests |

### VLAN plan

| VLAN | Use |
| --- | --- |
| 1 | unused (no port has PVID 1 except the trunks, which admit tagged only) |
| 10 | rig mgmt 10.40.0.0/24: Mac .1, switch .2, power .3, console server .4 |
| 11 | Wi-Fi stations' control 10.41.0.0/24: Mac .1, stations .11+ (no gateway, so test traffic never leaves by Ethernet; § 15) |
| 99 | home/internet (untagged on D2 and on the router port) |
| s10 | slot *s* WAN (the board's WAN port, access) |
| s20 | slot *s* LAN, the outer tag (tag stacking). Inside it: the board's untagged LAN, and its own 20/30/40 |
| s30 | slot *s* extra port (mgmt port, second LAN, …) |
| s40, s50 | slot *s* 10G ports (the R4's SFP+ WAN and LAN) |
| 9xx | link VLANs: board-to-board "virtual patch cables" |
| 999 | capture (mirror target towards D1), if mirroring goes through a VLAN |

About 25 VLANs at four slots; CRS3xx handles 4094.

### Addressing

- **Slot 1 keeps today's addresses:** WAN 10.42.0.0/24, board .2, Mac .1,
  BNG .254, lab 10.42.1.x. unity-os tools, plans and bank args bake those in.
- **Slots 2 and up** use 10.6*s*.0.0/24 for the WAN with the same host
  numbers (board .2, Mac .1, BNG .254) and 10.6*s*.1.0/24 for the lab.
  Because the host part is the same in every slot, the tools need only a
  `--slot` (or `RIG_SLOT`) setting. Slot 1 can be renumbered to 10.61 once
  the tools take that setting.
- **Board LANs** keep each image's own default (192.168.1.0/24 etc.) and may
  repeat across slots, since each sits in its own VLAN. The Mac host joins
  the LAN of only one slot at a time, the **focus slot** (§ 6).
- **Control ports per slot** on 127.0.0.1: lan-lab 479*s*0, isp-lab 479*s*1.
  Slot 1 keeps 47900/47901.

## 4. The board LAN and its own VLANs

The board's LAN already carries tagged VLANs 20/30/40 for guest, IoT and
hotspot. Behind a switch, two boards using the same tags would collide.

**Chosen: tag stacking (QinQ with an 802.1Q outer tag).** On a CRS3xx,
`tag-stacking=yes` with `pvid=s20` on the board's LAN port pushes an outer
tag *s*20 onto every frame that arrives, "regardless of whether a VLAN tag
already exists" (MikroTik's docs). On the way back, the port is an untagged
member of *s*20, so the switch pops the outer tag and the board gets its
frames as it sent them. MikroTik documents this, and CRS3xx users report
it, as running in the switch chip (98DX3236 on the CRS328).

- Both tags are ordinary 0x8100, so in the machine the lan-lab parents are
  a VLAN inside a VLAN: `en10.120` for the board's untagged LAN, and
  `en10.120.20/.30/.40` for its own VLANs. vcpe needs no 802.1ad support.
  It does need `macosnet` to accept a two-level parent (`en10.120.20`):
  today's parents are one level (`en13.40`). It does not today (spike S7):
  a small change.
- Every slot gets guest/IoT/hotspot at the same time, with stock images.
- *Risk:* a full-size frame with two tags is 1526 bytes on D1. The switch
  carries it (raise ether1's `l2mtu` if needed). Whether vmnet and the relay
  pass it is spike S2 (relay.go assumes "MTU 1500 plus the Ethernet
  header"). The fallback is an MTU of 1496 on the lab's inner VLAN ports,
  set on the lan-lab side only.

Alternatives, if tag stacking fails S2:

1. **802.1ad provider bridge** (`ether-type=0x88a8`, also offloaded on
   CRS3xx). It changes the whole bridge's tag type, which clashes with the
   ordinary VLANs every other port needs. Not suitable here.
2. **Unique tags per slot.** Each board's rig layer uses *s*21/*s*31/*s*41.
   That needs no QinQ, but the images stop being stock.
3. **VLANs follow the focus.** 20/30/40 are tagged only on the focus slot's
   LAN port. Only one slot at a time has those segments.

## 5. The switch

### Chosen: MikroTik CRS328-24P-4S+RM

| | |
| --- | --- |
| Ports | 24× 1G RJ45 with PoE+ (802.3af/at and passive), 4× 10G SFP+, console |
| PoE | 450 W total, in three groups of 8 ports at 150 W each; up to 30 W a port |
| Switch chip | Marvell 98DX3236, the same as the CRS326-24G-2S+ and the CRS305 |
| CPU | 800 MHz ARM, 512 MB RAM. Management only: switching is in the chip |
| OS | RouterOS v7 (dual-boot SwOS: use RouterOS) |
| Price | ~$450–530 new (US listings 2026-12-17) |

Why it fits:

- **QinQ by tag stacking in hardware** (§ 4).
- **Scriptable.** Its whole configuration is a text script (`/export`) that
  can live in the repo. RouterOS v7 has a REST API (`/rest`), which phase 3
  drives (spike S6 confirms it on the unit). SSH and SNMP are there too.
- **4× SFP+:** a 10G D1, both of the R4's 10G ports, and a Linux traffic
  host.
- **PoE+ on every port:** the console Pi and Wi-Fi station Pis, switchable per
  port from RouterOS. Boards are powered from the power strip (§ 7), so PoE
  is a convenience here, not a requirement. Without it, the CRS328 is
  justified by its 4 SFP+.
- **Port mirroring** in the switch chip, for captures (§ 6).

Things to watch:

- **Keep the bridge offloaded.** Use one bridge with `vlan-filtering=yes`
  and check every port shows the hardware offload flag (`H` in
  `/interface bridge port print`). A wrong setting quietly moves forwarding
  to the 800 MHz CPU. Make it a check in the rig's smoke test.
- **STP and port-up delay.** U-Boot's DHCP starts right after link-up. Mark
  board ports as `edge=yes` (or turn STP off on the bridge), spike S5.
- **No 2.5G copper.** The OPi5+'s 2.5G ports link at 1G. If 2.5G matters,
  add a CRS310-8G+2S+IN (8× 2.5G) on one of the SFP+ ports later.
- **Fan and noise:** it is a rackmount switch with a 500 W PSU. Check the
  noise at the bench.

### Comparable alternatives

| Model | Ports | QinQ | Scripting | Price | When to pick it |
| --- | --- | --- | --- | --- | --- |
| MikroTik CRS326-24G-2S+RM | 24× 1G + 2× SFP+, no PoE | Same chip, same tag stacking | Same RouterOS | ~$180–240 | Two SFP+ are enough (D1 + one R4 port). With boards on the power strip, the Pis can use PoE injectors or USB power |
| TP-Link TL-SG3428X | 24× 1G + 4× SFP+ | Port-based and selective QinQ (spec) | SSH CLI, SNMP, Omada; no REST listed | ~$300–350, end of sale | A non-MikroTik shop; scripting is harder |
| TP-Link TL-SG116E (smart) | 16× 1G | none | web UI only | ~$72–100 | Budget fallback: VLANs follow the focus, everything manual, 1G trunk |

Classes, for the record: an **unmanaged** switch can't separate boards. It is
one flat segment, so every board's WAN and LAN, the BNGs and the home router
hear each other's DHCP, and a board that bridges LAN to WAN during boot (the
RDK R4 does) makes a loop. Each isolated segment would still need its own
Mac adapter. A **smart** switch separates boards but has no QinQ and no
API.

## 6. What the switch gives tests

All of these are a RouterOS command today, which phase 1 runs by hand or
in a script. In phase 3 they become REST calls behind vcpe verbs:

- **Cable pull / plug:** `/interface ethernet disable ether5` takes away the
  board's WAN carrier, a real link loss unlike a netem drop. Covers WAN
  failover, DHCP re-lease and link-state tests.
- **Virtual patch cables:** put the C7's WAN and the R4's `lan2` in link VLAN
  901 for chained routers (today's physical cable), or two boards' ports in
  one VLAN for EasyMesh wired backhaul. Add D1 to the VLAN and vcpe can
  inject or observe on it.
- **Focus slot:** the switch makes D2 (ether2) a tagged member of the
  focus slot's *s*20 and of no other slot's. The Mac has a fixed VLAN
  interface per slot LAN (`rig-s1-lan` = tag 120, `rig-s2-lan` = 220, …), and
  only the focus slot's one gets a lease. So moving the focus is a switch
  change only (§ 13). Then `curl --interface`, `iperf-bound.py`, the web UI
  at 192.168.1.1:8080 and `ssh root@192.168.1.1` reach the board under test.
  Needed because slot LANs reuse 192.168.1.0/24.
- **Captures:** mirror a board port to a port the machine can see and
  tcpdump there. This replaces ad hoc captures on the BNG.
- **Speed and duplex forcing:** 10/100/1000 tests per port.
- **Power cycle** (§ 7): through the power strip's REST API; a helper Pi through `/interface ethernet poe set ether4 poe-out=off`.

## 7. Out-of-band: power and console

Both are on the mgmt VLAN, so neither adds USB to the Mac:

- **Power: a managed power strip.** Each board's power brick goes in its own
  switched outlet. The strip is on the mgmt VLAN with a local API and no
  cloud. That works the same for every board, the R4's 12 V brick included,
  with no splitters and no power budget to watch. It replaces "the user
  power-cycled it", which the C7 kexec work and the BE14 wedge needed. Verb:
  `vcpe rig power cycle s2`.
  - **Always on:** the switch, the Mac and the console Pi are not on switched
    outlets (or are locked on), so a mistaken "cycle all" can't cut the rig
    off from itself.
  - **After an outage:** set the strip to restore outlets in sequence, with
    the switch already up and the boards a few seconds apart, not all at
    once. The R4 and the C7 boot when power is applied; check any new board
    does too.
  - **Bricks:** wall-wart bricks block neighbouring outlets. Use short
    extension leads (or IEC C13 → NEMA 5-15R pigtails on a rack PDU).
  - **Watchdog:** the Digital Loggers strip's AutoPing can cycle an outlet
    when a board stops answering, as a last-resort backstop for unattended
    runs. Off by default; vcpe drives the cycles itself.
  - PoE stays for the helper Pis (console, Wi-Fi stations), switchable from
    RouterOS.

  Options (US prices from listings, 2026-12-17; check before buying):

  | Option | Outlets / control | Rough price | Notes |
  | --- | --- | --- | --- |
  | **Digital Loggers Web Power Switch Pro (chosen)** | 8× NEMA 5-15, Ethernet; REST API, SSH, SNMP, HTTPS, scripting, AutoPing | ~$200–230 (DLI lists the Pro 10 at $229) | Built for benches like this; no cloud or subscription. Check whether a power cord is included |
  | APC AP7900B switched rack PDU | 8× NEMA 5-15, Ethernet; SNMP, SSH, web | ~$900–1,200 (MSRP $1,095) | Very dependable, but costly and listed as end of life |
  | CyberPower PDU41004 switched PDU | 8× IEC C13, 100–240 V; Ethernet, SNMP, web | ~$640–720 | C13 outlets need adapter cords; listed as end of life. (The PDU15SWHVIEC8FNET is 200–240 V only: not for US 120 V) |
  | TP-Link Kasa HS300 smart strip | 6× NEMA 5-15 + 3 USB; **Wi-Fi only**, local API unofficial (python-kasa) | ~$51–98 (list $79.99) | Cheapest. Needs a Wi-Fi network for control (the home Wi-Fi, reached from the Mac on en12), not the mgmt VLAN; less dependable unattended |

- **Console:** the RPi 3B+ on ether22 (mgmt VLAN, PoE HAT) with USB-serial
  adapters for the boards, serving them with `ser2net` (TCP port 70*s*0 per
  slot). The serial adapters live on the Pi, not the Mac. netconsole over the
  slot's WAN stays the primary console where it works (it does on the R4 and
  the C7).
- **Recovery paths** to keep working: the R4's TFTP/netboot (U-Boot, on the
  untagged slot WAN, Mac 10.42.0.1 on D2.110) and the C7's TFTP recovery
  (192.168.0.66). The C7's recovery needs a temporary host address in its
  slot's LAN VLAN.

## 8. Throughput budget

Board tests are where bandwidth matters. Today a gigabit board gets 941
Mbit/s each way, with WAN and LAN on separate adapters.

- With one trunk, a LAN→WAN test crosses D1 twice, once in each direction.
  Full duplex keeps one direction of a test within 1G per direction on D1.
  **So a single gigabit board still fits a 1G D1** (spike S3 confirms it).
  Bidirectional runs, or two slots at once, do not.
- The relay was measured at 2.5 Gbit/s up and 3.5 down on one adapter
  (README, 2026-12-08). That is the ceiling for everything behind D1,
  whatever D1's link speed.
- **10G D1:** a Thunderbolt 10G adapter (still one adapter) into
  `sfp-sfpplus1` through a 10GBASE-T SFP+ module. Those modules run hot,
  and some limit cable length: check the module is supported. This covers
  several gigabit slots at once, or up to the relay's ceiling.
- **The R4's 10G ports** (sfp2/sfp3) need a 10G peer on the other side that
  isn't the relay. That is the Linux traffic host on `sfp-sfpplus4`: a mini
  PC with 10G, running vcpe or iperf natively with real macvlans. Because of
  the switch, moving the whole trunk to that host later is just "point VLANs
  at sfp4". The Mac keeps D2 and drives the rig. That is the long-term end
  state if the Mac relay becomes the limit.

## 9. How it maps onto vcpe

What exists and carries over unchanged: macvlan networks on Mac adapters
(`macosnet`), VLAN parents (`en13.40`), the BNG with its zone and lab, the
lan-lab container, `addressing: none`, and up to 10 active deployments.

**Phase 1 (slot 1, the R4):** the boardrig manifest's parents change from
`en10` / `en13` / `en13.N` to `en10.110` / `en10.120` / `en10.120.N`. The
only vcpe code needed is two-level VLAN parents in `macosnet` (S7: not
supported yet). Until then, `en10.120` alone carries the
untagged LAN, and `en10.20/.30/.40` can be used with 20/30/40 forwarded
untouched (no tag stacking on ether6, 20/30/40 tagged on ether1 and
ether6) for slot 1 only. One socket_vmnet
bridge and relay (en10). The switch is configured from the checked-in
script (§ 13).

**Phase 2: one deployment per slot, plus power and console.** Example,
`manifests/rig/slot-2.yaml`:

```yaml
apiVersion: vcpe.dev/v1
kind: Deployment
metadata:
  name: rig-s2
  labels: { rig.slot: "2", board: archer-c7 }
spec:
  networks:
    - role: wan
      driver: macvlan
      driverOptions: { parent: en10.210 }      # D1, VLAN 210
      ipamDriver: none
      ipv4: { cidr: 10.62.0.0/24, gateway: 10.62.0.254, pool: { start: 10.62.0.2, end: 10.62.0.2 } }
    - role: lan
      driver: macvlan
      driverOptions: { parent: en10.220 }      # outer tag 220: the board's untagged LAN
      ipamDriver: none
      ipv4: { cidr: 192.168.1.0/24, gateway: 192.168.1.1 }
    - role: lan20
      driver: macvlan
      driverOptions: { parent: en10.220.20 }   # the board's own VLAN 20, inside 220
      ipamDriver: none
      ipv4: { cidr: 10.43.20.0/24, gateway: 10.43.20.1 }
    # lan30, lan40 the same way
  services:
    - name: bng          # as boardrig, addresses 10.62.0.x, lab diagPort 47921
    - name: lan          # lan-lab, ports ["127.0.0.1:47920:7000"]
```

These can be generated from the rig description below, so they are not
written by hand.

**Phase 3: a rig description and a switch driver.** One file names the
hardware, and vcpe reconciles the switch (RouterOS REST), power and
console from it, in the same plan → apply flow as the manifest:

```yaml
apiVersion: vcpe.dev/v1
kind: Rig
metadata: { name: bench }
spec:
  trunk:  { adapter: en10, switchPort: ether1 }   # D1 (sfp-sfpplus1 at 10G later)
  host:   { adapter: en12, switchPort: ether2 }   # D2
  switch: { kind: routeros, address: 10.40.0.2, credentialsRef: rig-switch }
  power:
    strip: { kind: dli, address: 10.40.0.3, credentialsRef: rig-power }
    outlets: { s1: 1, s2: 2, s3: 3, s4: 4 }        # strip outlet per slot
    alwaysOn: [7, 8]                               # switch, console Pi
  console: { kind: ser2net, address: 10.40.0.4 }
  slots:
    - id: 1
      board: bpi-r4
      ports: { wan: ether5, lan: ether6, mgmt: ether7, lan2: ether8, wan10g: sfp-sfpplus2, lan10g: sfp-sfpplus3 }
      lanMode: tag-stacking
    - id: 2
      board: archer-c7
      ports: { wan: ether9, lan: ether10 }
      lanMode: tag-stacking
  links:
    - { vlan: 901, ports: [s2.wan, s1.lan2] }     # C7 behind the R4
```

New verbs (sketch): `vcpe rig apply`, `vcpe rig port s1.wan down|up`,
`vcpe rig link add 901 s2.wan s1.lan2`, `vcpe rig focus s2`,
`vcpe rig power cycle s2`, `vcpe rig console s2`, `vcpe rig mirror s1.wan`.
`vcpe rig apply` also checks that every bridge port is hardware-offloaded.
Per the repo's practice, each lands as an openspec change.

## 10. Images under test (OS-agnostic)

The rig doesn't care what the board runs. It gives every slot a WAN with an
ISP and a LAN with clients. Per image:

| Image | WAN-side needs | LAN-side needs | Boot path |
| --- | --- | --- | --- |
| Unity OS | controller.isp.test, images/objects, netconsole :6666, ctl | lan-lab devices, hotspot VLAN 40 | loader + eMMC banks; push via controller |
| OpenWrt (+Unity) | DHCP, NTP, DNS | lan-lab, web :8080 via focus | U-Boot netboot (TFTP from the Mac on D2.s10) / sysupgrade |
| RDK-B (unity-image / full) | WebPA, WebConfig on mgmt (exists in boardrig) | lan-lab; mgmt port lan3 → VLAN s30 | SD card |

## 11. Spikes

| # | Question | How |
| --- | --- | --- |
| S1 | Do the Mac host's VLAN interfaces on D2 coexist with the home network as the default route, with no service-order surprises? | `networksetup -createVLAN` on en12, manual IP and no router; check `route get default`. Can run before the switch arrives (VLANs only need a tag-passing peer) |
| S2 | Do vmnet bridged + the relay pass 1526-byte double-tagged frames? | On the switch: a tag-stacked port with a Linux or board peer; `ping -s 1472 -M do` across en10.120.20 in the machine |
| S3 | A gigabit board's LAN→WAN line rate with WAN and LAN on one 1G trunk | The R4 on ether5/ether6, iperf both ways |
| S4 | Does the relay keep up with ~1 Gbit/s each way at once? | Bidirectional iperf; watch the relay's dropped counter |
| S5 | Does U-Boot/TFTP netboot work behind the switch (STP/port-up delay racing U-Boot's DHCP)? | `edge=yes` on board ports; R4 netboot timing |
| S6 | Is the bridge hardware-offloaded with tag stacking on, and does RouterOS REST cover port enable, VLAN membership, PoE and mirroring on the CRS328? | `H` flags; `curl https://10.40.0.2/rest/interface` |
| S8 | Does the power strip's REST API switch single outlets, and does each board come back unaided after its outlet cycles? | Cycle each slot's outlet; time each board to its first lease |
| S9 | Does the BE200 work in the HP (2009 i7-860, PCIe 1.0 x1)? Do 6 GHz, 320 MHz and multi-link work on its kernel? | Fit the kit; `iw list`; join the R4's 6 GHz BSS; try the HWE 7.0 kernel for MLO. If the card won't come up, fit the MT7925 kit |
| S10 | Does the RPi4's kernel have `mt7925u`, and what does an MT7925 USB stick reach on it? | `modinfo mt7925u`; iperf over the stick against the slot WAN |
| S11 | Can `rig-sta-ios` join networks with `NEHotspotConfiguration` under our developer account, and does a USB port forward reach its HTTP control while its traffic stays on Wi-Fi? | A test build on one iPhone 11 |
| S7 | **Answered 12-17: not yet.** `macosnet.FromNetworks` (adapters.go:71) splits the parent at the first dot and parses the rest as one VLAN ID, so `en10.120.20` fails with "VLAN must be 1-4094". Needed: VLANs as paths (`120`, `120.20`), and an NM profile for a VLAN on a VLAN (`nmcli … type vlan dev en10.120 id 20`, ensure.go:553). A small openspec change | Unit test in adapters_test, then a manifest on the bench |

## 12. Open questions

- One controller for all slots, or one per slot? The Mac host has an address
  in every slot WAN, so one controller listening on all of them works.
- Should the Mac host keep addresses in every slot's WAN, or should
  host-side services (TFTP, unity-iperf, the controller) move into each
  slot's deployment as containers? Moving them would free D2 of slot VLANs
  entirely.
- Wi-Fi: how many iPhone 11s become stations, and do any of your own phones join scripted runs, or stay manual? (§ 15)
- RF isolation between slots: the R4 and the C7 already collided on 5 GHz
  channel 149. Should the rig own per-slot channels, or provide shielded
  boxes?
- How should the rig's state live alongside vcpe's state root
  (`schemaVersion: vcpe.dev/v1`)?
- Where do the switch credentials live (vcpe `spec.secrets`, the macOS
  keychain)?

## 13. Phase 1 build

### Port map (CRS328-24P-4S+RM)

PVID = the VLAN that untagged frames arriving on the port join. "TS" =
tag stacking on.

| Port | Cable | PVID | Untagged in | Tagged in | Notes |
| --- | --- | --- | --- | --- | --- |
| ether1 | Mac en10 (D1, trunk to the Podman machine) | — (admit tagged only) | — | every slot VLAN, 9xx, 999 | No 99 or 10: the machine never sees the home LAN. Moves to sfp-sfpplus1 at 10G |
| ether2 | Mac en12 (D2, host link) | 99 | 99 | 10, 11, 110, 210, 310, 410, and the focus slot's *s*20 | macOS VLAN interfaces (below) |
| ether3 | Home router LAN port | 99 | 99 | — | Internet, for the Mac only |
| ether4 | Power strip (Ethernet) | 10 | 10 | — | mgmt, 10.40.0.3 |
| ether5 | R4 `wan` | 110 | 110 | — | Slot 1 WAN (BNG s1, Mac 10.42.0.1) |
| ether6 | R4 `lan1` | 120, TS | 120 | — | Slot 1 LAN; the board's 20/30/40 ride inside 120 |
| ether7 | R4 `lan3` | 130 | 130 | — | RDK image's mgmt namespace (10.9.0.1) |
| ether8 | R4 `lan2` | 901 | 901 | — | Link VLAN: the C7's WAN when it is chained |
| ether9 | C7 WAN | 210 (901 when chained) | 210 | — | Slot 2 WAN (BNG s2, 10.62.0.x) |
| ether10 | C7 LAN | 220, TS | 220 | — | C7 LAN 10.45.0.x (its rig plan) |
| ether11 | OPi5+ port A | 310 | 310 | — | Slot 3 WAN (at 1G) |
| ether12 | OPi5+ port B | 320, TS | 320 | — | Slot 3 LAN |
| ether13 | reRouter CM4 WAN (CM4 PHY) | 410 | 410 | — | Slot 4 WAN (BNG s4, 10.64.0.x) |
| ether14 | reRouter CM4 LAN (LAN7800) | 420, TS | 420 | — | Slot 4 LAN |
| ether15–18, ether21 | spare | — (disabled) | — | — | Slots 5–6, extra WANs |
| ether19 | sta-ts: HP workstation (BE200) | 11 | 11 | — | Station control, 10.41.0.11 (§ 15) |
| ether20 | sta-pi4: RPi4 (PoE HAT) | 11 | 11 | — | Station control, 10.41.0.12 |
| ether22 | Console Pi (the RPi 3B+, PoE HAT), 10.40.0.4 | 10 | 10 | — | mgmt. Keep its PoE on: it's the rig's console, like an always-on outlet |
| ether23 | Capture | — | — | — | Mirror target |
| ether24 | Bench access to mgmt (laptop) | 10 | 10 | — | Recovery if D2 is down |
| sfp-sfpplus1 | D1 at 10G (later) | | | | |
| sfp-sfpplus2/3 | R4 SFP+ WAN / LAN (10G) | 140 / 150 | | | Need a 10G peer: sfp4 |
| sfp-sfpplus4 | Linux traffic host (later) | — | — | 140, 150, … | |

### The focus slot (Mac host on one board's LAN)

A frame in *s*20 with no inner tag is the board's untagged LAN. So a macOS
VLAN interface with tag *s*20 on D2 sits on that LAN, and gets a lease from
the board like today's en13 did.

- The Mac has one such interface per slot, fixed: `rig-s1-lan` (120),
  `rig-s2-lan` (220), and so on. They're created once and never touched.
- The switch makes ether2 a tagged member of the focus slot's *s*20 only.
  The other interfaces hear nothing and sit on a 169.254 address, so only
  one 192.168.1.0/24 is live on the Mac at a time.
- Moving the focus is one RouterOS command (remove ether2 from the old
  *s*20's tagged list, add it to the new one). In phase 3, `vcpe rig focus
  s2` runs it over REST.
- Tools that name an interface (`iperf-bound.py --iface`, `curl
  --interface`) name the slot's `rig-sN-lan`.

### Mac host addresses (D2)

All manual, with no router, so the default route stays on en12's untagged
home network:

| Interface (on en12) | VLAN | Address | Used for |
| --- | --- | --- | --- |
| en12 itself | 99 untagged | DHCP from the home router | Internet, default route; first in the service order |
| rig-mgmt | 10 | 10.40.0.1/24 | Switch (WinBox/SSH/REST), power, console |
| rig-s1 | 110 | 10.42.0.1/24 | Slot 1: controller, TFTP, unity-iperf, netconsole (today's en10 address) |
| rig-s2 | 210 | 10.62.0.1/24 | Slot 2, the same services |
| rig-sta | 11 | 10.41.0.1/24 | SSH to the Wi-Fi stations |
| rig-s1-lan, rig-s2-lan, … | 120, 220, … | DHCP from the board (only the focus slot's answers) | `curl --interface`, iperf-bound.py, the web UI, ssh to 192.168.1.1. Kept below en12 in the service order, so the board's router never becomes the default route |

### The switch configuration (sketch, to test on the bench)

Kept as `platform/rig/crs328-bench.rsc` (path to decide) and applied with
`/import`. A slot-1 excerpt; the full file has every port in the table:

```routeros
/interface bridge add name=rig vlan-filtering=no protocol-mode=rstp
/interface bridge port
add bridge=rig interface=ether1 frame-types=admit-only-vlan-tagged        ;# D1
add bridge=rig interface=ether2 pvid=99                                   ;# D2
add bridge=rig interface=ether3 pvid=99 frame-types=admit-only-untagged-and-priority-tagged
add bridge=rig interface=ether4 pvid=10 frame-types=admit-only-untagged-and-priority-tagged edge=yes
add bridge=rig interface=ether5 pvid=110 frame-types=admit-only-untagged-and-priority-tagged edge=yes
add bridge=rig interface=ether6 pvid=120 tag-stacking=yes edge=yes        ;# R4 lan1, QinQ
add bridge=rig interface=ether7 pvid=130 frame-types=admit-only-untagged-and-priority-tagged edge=yes
/interface bridge vlan
add bridge=rig vlan-ids=10  tagged=rig,ether2 untagged=ether4
add bridge=rig vlan-ids=99  untagged=ether2,ether3
add bridge=rig vlan-ids=110 tagged=ether1,ether2 untagged=ether5
add bridge=rig vlan-ids=120 tagged=ether1,ether2 untagged=ether6        ;# ether2: slot 1 in focus
add bridge=rig vlan-ids=130 tagged=ether1 untagged=ether7
/interface vlan add interface=rig name=mgmt vlan-id=10
/ip address add interface=mgmt address=10.40.0.2/24
/interface bridge set rig vlan-filtering=yes
```

Before relying on it: check the `H` flags, check the management address
answers only on VLAN 10, and set `/ip service` so that only SSH and
HTTPS/REST are on, from 10.40.0.0/24.

### Parts and rough cost

| Item | Have? | Rough cost |
| --- | --- | --- |
| MikroTik CRS328-24P-4S+RM | no | ~$450–530 |
| D1 and D2 adapters | yes: en10, en12 (AX88179B) | — |
| Patch cables, about 16 | probably | small |
| Managed power strip (Digital Loggers Web Power Switch Pro) | no | ~$200–230 |
| Short extension leads for the bricks | maybe | small |
| USB-serial adapters + a PoE HAT for the RPi 3B+ (ser2net) | the Pi; adapters? | not priced yet |
| Intel BE200 desktop kit (PCIe x1 adapter, bracket, antennas) for sta-ts | no | ~$36–63 |
| MT7925 desktop kit (fallback for sta-ts, or a later station) | no | ~$27–32 |
| PoE HAT for the RPi4 | ? | not priced yet |
| Later: MT7925 USB stick (Netgear A9000 class) for sta-pi4 | no | not priced yet |
| Later: Thunderbolt 10G adapter + 10GBASE-T SFP+ module (10G D1) | no | not priced yet |
| Later: SFP+ DACs/modules for the R4 and a Linux traffic host | no | not priced yet |

Freed by the move: the en13 and en14 adapters, and the en13 socket_vmnet
daemon.

### Runbook: today's boardrig onto the switch (slot 1 only)

Rollback at any step: put the cables back (en10 → R4 `wan`, en13 → R4
`lan1`) and `vcpe up` the old manifest.

1. **Set up the switch on the bench**, before it carries anything:
   - Boot RouterOS v7 (not SwOS) and update to the current stable release.
   - Import the bench script. Check the `H` flags.
   - Export the result (`/export file=…`) and commit it beside the manifests.
2. **The Mac's network settings (you; they need admin):**
   - Create `rig-mgmt`, `rig-s1` and `rig-s1-lan` on en12.
   - Check that en12 is first in the service order and that `route get
     default` still goes out en12 (spike S1).
   - Take 10.42.0.1 off en10. It moves to `rig-s1`, and en10 becomes the
     machine's trunk only. Check that the socket_vmnet bridge on en10 still
     forwards with no IPv4 on en10; if not, give en10 a link-local only.
3. **Take the deployment down:** `vcpe down --name boardrig --force`. Its
   networks keep their old parents otherwise.
4. **Cable it:** en10 → ether1, en12 → ether2, home router → ether3, R4
   `wan` → ether5, `lan1` → ether6, `lan3` → ether7. While Wi-Fi isn't on
   the home SSID, the Mac is offline between unplugging en12 and ether2/3
   coming up.
5. **The manifest** (`manifests/dev/board-rig.yaml`): wan `parent:
   en10.110`, lan `en10.120`, lan20/30/40 `en10.120.20/.30/.40` (after S7).
   Until S7 lands: ether6 without tag stacking, VLANs 20/30/40 tagged on
   ether1 and ether6, and lan20/30/40 on `en10.20/.30/.40`. That's fine
   while slot 1 is the only board with those segments. Then
   `vcpe up --manifest manifests/dev/board-rig.yaml --allow-disruptive`.
6. **Prove parity with today** (record the results in
   platform/macos/README.md as the 12-08 proof did):
   - The board leases 10.42.0.2 and the controller welcomes it. A bank
     confirms.
   - dev1–8 lease. hot1 through the WAG on VLAN 40, inside 120 (S2).
   - iperf 941/941 through the board (S3), and bidirectional (S4).
   - webfaults matches 98/100.
   - netconsole and `ctl.py` work against 10.42.0.1 on `rig-s1`.
   - U-Boot netboot (card-fip u-boot) still fetches within its watchdog
     (S5).
   - A cable pull: `ether5` disabled for 10 s, the board re-leases.
7. **Retire:** unplug the en13 and en14 adapters. Uninstalling
   `local.unity-rig.socket_vmnet.en13` and dropping en13 from vcpe's
   `adapters` list need your sudo and OK.
8. **Slot 2** (the C7) next: ether9/ether10, deployment `rig-s2` (§ 9),
   `rig-s2` on the Mac. To chain it behind the R4, set ether9's PVID to 901.

## 14. Test scenarios

| Scenario | Images | How on this rig | Unattended? |
| --- | --- | --- | --- |
| Bring-up smoke: lease, NTP, DNS, LAN clients, NAT | all | Slot WAN + lan-lab; the existing gate and check scripts with the slot's addresses | yes |
| Netboot / bank push / recovery | Unity OS, OpenWrt | TFTP and the controller from the Mac on `rig-sN`; netconsole on the slot WAN; a power cycle from the strip | yes |
| A/B of two images on one board | all | Same slot, same cables. The 12-01 Unity-vs-OpenWrt comparisons, with no re-cabling | yes |
| Chained routers (double NAT, upstream DHCP edge cases) | all | Link VLAN 901: the C7 behind the R4 | yes (a PVID change) |
| Guest / IoT / hotspot segments | Unity OS, OpenWrt | Every slot at once, inside its *s*20 (tag stacking) | yes |
| WAN cable pull, carrier loss, re-lease, failover | all | `ether` disable/enable; a second WAN on a spare port for failover | yes |
| ISP faults (loss, delay, refused, NXDOMAIN) | all | The BNG lab sidecar, per slot (exists) | yes |
| RDK management: WebPA, WebConfig, mgmt port | RDK-B | boardrig's webpa/webconfig on mgmt (exists); lan3 on VLAN 130 | yes |
| EasyMesh wired backhaul | Unity OS, OpenWrt | Two boards' ports in one link VLAN | yes |
| Wi-Fi throughput and rate tests | all | Mac (Apple, 160 MHz) and sta-ts (Intel, 320 MHz), one at a time, settled; server at the slot WAN | yes |
| Several clients at once (DHCP, fairness, band steering, association limits) | all | Mac + sta-ts + sta-pi4 + iPhone 11s (+ phones by hand) | yes, except your own phones |
| Older-client compatibility | all | sta-pi4's and the RPi 3B+'s built-in Wi-Fi 5 1×1 (and pinned to 2.4 GHz, for a 2.4 GHz-only client) | yes |
| Roaming and BSS transition (802.11k/v/r) | Unity OS, OpenWrt | Two APs (R4 + C7, or a second R4) with sta-ts scripted by `wpa_cli`; the Mac shows Apple's own policy | yes (sta-ts) |
| Over-the-air captures | all | A spare card in monitor mode (the MT7925 kit in sta-ts, or a USB stick on a Pi) | yes |
| Gigabit throughput | all | One slot at a time on the 1G D1; several at once with the 10G D1 | yes |
| 10G (the R4's SFP+) | Unity OS, OpenWrt | sfp2/sfp3 against the Linux traffic host on sfp4 | later |

## 15. Wi-Fi client stations

The Mac's own Wi-Fi is a good real-world client, but on its own it can't
cover full client testing:
- It's **one** client, so there are no tests with several clients at once.
- Its **chip has fixed limits**: 160 MHz maximum on 6 GHz, one multi-link
  link at a time, "Forty MHz Intolerant" on 2.4 GHz, 2×2.
- **macOS gives little control**: no fixed rates or widths, no scripted
  roaming, no monitor mode, and joins can be flaky.

So the rig adds Linux stations, each controlled over Ethernet from the Mac.

### The stations

| Station | Hardware | Wi-Fi | Role | Notes |
| --- | --- | --- | --- | --- |
| **mac** | The Mac's en0 (Apple N1) | Wi-Fi 7, 2×2, up to 160 MHz, one multi-link link at a time | The real Apple client; existing tooling (`wifi-measure.py`, airportd logs) | Wait 45–60 s after a join before measuring (its scans and dozes) |
| **sta-ts** | HP workstation `stepherg-ts` (i7-860, 12 GB, Ubuntu 24.04) | **Intel BE200** on a PCIe x1 adapter: Wi-Fi 7, 2×2, **320 MHz**, 6 GHz | The full-control client: fixed rates and widths (`iw`), scripted roaming and BSS transition (`wpa_supplicant`), monitor mode | The free slots are PCIe 1.0 x1, which caps it at ~1.6–1.8 Gbit/s. The BE200 isn't confirmed on a 2009 platform (spike S9); the MT7925 kit is the fallback. Multi-link may need the HWE 7.0 kernel |
| **sta-pi4** | RPi4 | Built-in CYW43455: Wi-Fi 5, 1×1, 2.4 + 5 GHz. Later an **MT7925 USB stick** (Wi-Fi 7, MediaTek) | An older client now; a second Wi-Fi 7 client (a different vendor from Intel and Apple) later | The built-in radio's firmware does most of the stack itself (`brcmfmac`), so control is limited. The stick needs `mt7925u`, kernel 6.7+ (spike S10). PoE HAT from the CRS328 |
| **pi3** (not a station by default) | RPi 3B+ | Built-in CYW43455: Wi-Fi 5, 1×1, 2.4 + 5 GHz (the same chip as the RPi4) | The rig's console server (§ 7); on demand, an extra older client for tests with several clients at once | Ethernet runs over USB 2 (~300 Mbit/s), which is fine for control. Its Wi-Fi traffic and the USB-serial consoles share that USB 2 bus, so keep test traffic light while it serves consoles |
| **iph-1, iph-2, …** | Spare iPhone 11s | Wi-Fi 6, 2×2, 2.4 + 5 GHz only (no 6 GHz), 80 MHz | The real iOS client: private Wi-Fi addresses, iOS roaming (802.11k/v/r), power save, captive-portal checks; extra clients for tests with several at once | Controlled over USB from the Mac, below. No 6 GHz and no Wi-Fi 7 |
| **phones** | Your own Wi-Fi 7 phones | Varies | Manual interoperability checks | Not scripted |

The **reRouter CM4 is not a station**: it stays the slot 4 router under
test. With a USB stick it could be one, but the RPi4 does that job without
taking a board slot.

Rejected options:
- **A USB Wi-Fi stick on the Mac:** macOS has no drivers for third-party
  Wi-Fi, and the Podman machine can't pass USB through.
- **A second R4 as a client:** its MT7996 is AP silicon. Its client and
  multi-link support is unproven, and as a client it would test the chip
  against itself. A second R4 is still worth having as a second **AP**, for
  roaming and mesh tests.

### iPhone 11 stations

The spare iPhone 11s become scripted stations. iOS allows only a few ways
in, so each layer below does one job.

- **Control over USB, traffic over Wi-Fi.** The phones have no Ethernet.
  They sit on a powered USB hub on the Mac, which is a hub, not a network
  adapter. Commands go over USB, and test traffic goes over Wi-Fi only, as
  with the other stations. Don't fit a Lightning Ethernet adapter: iOS would
  then route the test traffic over it.
- **Joining and leaving, with no app:** `cfgutil` (Apple Configurator's
  command line) installs a Wi-Fi configuration profile for the SSID, and
  removing it makes the phone forget the network. Supervise the phones in
  Apple Configurator first, so profiles install with no prompt on the
  phone. That means erasing them, which is fine for spares.
- **Observing, with no app:** `pymobiledevice3` streams the phone's syslog.
  `wifid`'s association, roaming and power-save lines are the iPhone
  counterpart of airportd's on the Mac. It also takes screenshots, reboots
  the phone and reports battery health.
- **Traffic, with a small app of our own (`rig-sta-ios`):** it joins an SSID
  with `NEHotspotConfiguration`, runs a TCP/UDP throughput test against
  `unity-iperf` or an iperf3 server, and serves the same verbs as `rig-sta`
  over HTTP. The Mac reaches that HTTP port through a USB port forward
  (`pymobiledevice3 usbmux forward`), so control never touches Wi-Fi. The
  Hotspot Configuration capability may need a paid Apple developer account
  (spike S11).
- **Flows through screens:** XCUITest (or Appium) drives Settings, a captive
  portal, or the Unity web UI in Safari. It's the least reliable layer, so
  only where a test needs it.

What an iPhone can't give:
- **Link figures:** an app can read the SSID, but not the RSSI, MCS, width
  or NSS. Take those from the AP's station table and from the syslog.
- **Background runs:** iOS suspends an app that isn't on screen. Keep
  `rig-sta-ios` in front with Auto-Lock set to Never and Guided Access on.
- **Reboots by power cut:** removing power only stops charging. Reboot with
  `pymobiledevice3` over USB.
- **Wi-Fi 7 or 6 GHz:** the iPhone 11 is Wi-Fi 6 on 2.4 and 5 GHz.

Housekeeping:
- **Batteries:** old phones charging all the time can swell. Leave Optimized
  Charging on, and check battery health with `pymobiledevice3` now and then.
- **iOS version:** iOS 26 runs on the iPhone 11. Check whether the next
  release still does before relying on an update.
- **Accounts:** no Apple Account is needed on a supervised station phone.
  Leaving it signed out keeps iCloud and App Store traffic out of the tests.

### How stations are wired and driven

- **Control over Ethernet, test traffic over Wi-Fi only.** Each station's
  Ethernet is on VLAN 11 (10.41.0.0/24), which has no gateway. Its only
  default route comes from the Wi-Fi lease, so test traffic can't leak
  onto the wire. Bind `iperf` to the Wi-Fi address as well.
- **Servers** sit behind the board, as for wired tests: the slot's BNG lab
  iperf3 (10.42.0.254 in slot 1), or `unity-iperf` on the Mac's `rig-s1`
  (10.42.0.1). The station's traffic then crosses the AP, the board and
  its WAN, which is the path under test.
- **Software updates:** VLAN 11 has no internet. Update a station on the
  home network, or through a proxy on the Mac.
- **Power:** sta-pi4 runs on PoE from the CRS328, so it can be power-cycled
  from RouterOS. sta-ts is a PC: leave it on unswitched power.
- **One interface, one job:** a station's Wi-Fi joins one BSS at a time. For
  captures, a second card (the MT7925 kit in sta-ts, or a USB stick on a
  Pi) runs in monitor mode.

### A common station interface (sketch)

Every Linux station gets the same small script (`rig-sta`), so the Mac
drives them alike over SSH. The Mac's own en0 gets the same verbs, wrapped
around `wifi-measure.py`:

```
rig-sta join   --ssid S --psk-file F [--band 6] [--bssid B]   # wpa_supplicant; wait for a lease
rig-sta status                                            # BSSID, band, width, MCS, NSS, RSSI (iw)
rig-sta pin    --width 80 --mcs 9 --nss 2                 # fixed rates (iw set bitrates), where the driver allows
rig-sta roam   --bssid B | --btm                          # wpa_cli roam / accept BSS transition
rig-sta run    iperf --server 10.42.0.254 --secs 10 [--reverse]
rig-sta leave                                             # and forget the network
```

In phase 3 this becomes part of the `Rig` file:

```yaml
  stations:
    - { name: mac,     kind: macos, iface: en0 }
    - { name: sta-ts,  kind: linux, address: 10.41.0.11, iface: wlan0, power: none }
    - { name: sta-pi4, kind: linux, address: 10.41.0.12, iface: wlan0, power: { kind: poe, port: ether20 } }
    - { name: iph-1,   kind: ios,   udid: <from pymobiledevice3 usbmux list>, control: usb }
```

with verbs such as `vcpe rig sta join sta-ts --slot 1 --ssid home` and
`vcpe rig sta run sta-ts iperf`.
