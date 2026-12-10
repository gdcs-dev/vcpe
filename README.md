# Podman vCPE

vCPE is a local development and testing environment for containerized broadband
components (BNG, GATEWAY, WebPA, WebConfig, XB10, and client peers) on Podman.

The only operator command is `vcpe` (the Go control plane). It reconciles a
declarative desired-state manifest into Podman projects. Top-level scripts in
`scripts/` are retired stubs and are not a working operator path.

## Project Layout

- `controlplane/`: Go control-plane binaries and packages (the `vcpe` operator)
- `services/`: curated compose files and service assets per service type
- `platform/`: host networking helpers and shared shell libs
- `docs/`: architecture, networking, and runbook documentation

Health endpoint and status behavior is documented in [docs/health.md](docs/health.md).

## Build

```bash
cd controlplane
go build -o bin/vcpe ./cmd/vcpe
```

You can also run directly: `go run ./controlplane/cmd/vcpe/main.go`.

On macOS, initialize and start a Podman machine once:

```bash
podman machine init
podman machine start
```

Wireless development requires the dynamic hwsim machine image:

```bash
podman machine init \
	--image docker://ghcr.io/gdcs-dev/vcpe/machine-os:6.1
podman machine set --rootful
podman machine start
```

This image intentionally boots with no wireless PHYs. The vCPE control plane
allocates and attaches declared radios through `/usr/libexec/vcpe/vcpe-hwsim`
after their target containers start.

Build and run the maintained tri-band, 24-VAP WPA3-Personal example with:

```bash
vcpe build --manifest manifests/dev/wireless.yaml
vcpe up --manifest manifests/dev/wireless.yaml
vcpe status --name wireless
vcpe down --name wireless
```

The three stations use `ghcr.io/gdcs-dev/client` built from `services/client`
through the existing `generic-container` type. Wired clients in
`manifests/dev/example.yaml` select the same image with `interfaces[]` instead
of `radios[]`; a client can declare both. Every client manifest sets
`config.command: ["/usr/local/bin/client"]` because the generated Compose
entrypoint overrides the image CMD. The former `wireless-client` image, command,
and status path are not supported; update existing manifests to the new image,
build context, and command. `vcpe build --manifest <path>` builds the image
selected by that manifest, and `vcpe stamp` pins its release tag with the other
first-party services. The development passphrase must contain 8 through 63 printable
ASCII characters. This development-only manifest carries a literal credential
so it runs without environment setup; use an `env` or `file` provider for
non-development deployments. Credentials are not written to ordinary generated
artifacts.

For host-network reconciliation on macOS, `vcpe` auto-detects and delegates Linux
network commands to the Podman machine host. You can force delegation explicitly:

```bash
export VCPE_HOSTNET_DELEGATED=1
```

## Quick Start

Discover bundled manifests or create one interactively:

```bash
vcpe manifest list                      # see available manifests
vcpe manifest build                     # interactive wizard — create a new manifest
```

Bring up the full example deployment:

```bash
vcpe up --manifest manifests/example.yaml
vcpe status --name example
vcpe logs   --name example
vcpe down   --name example
```

Manifests use the `vcpe.dev/v1` `Deployment` schema. The deployment identity is
`metadata.name`; `customer` is at most an opaque label under `metadata.labels`.

If you change a deployment in a disruptive way (for example a network CIDR
change), acknowledge it explicitly:

```bash
vcpe up --manifest manifests/example.yaml --allow-disruptive
```

## Commands

| Command | Description |
|---------|-------------|
| `vcpe build` | Build or pull service images from a manifest |
| `vcpe push` | Push service images to their registries |
| `vcpe stamp` | Pin image tags in one or more manifests to a version (no git ops) |
| `vcpe release` | git commit+tag+push pre-stamped manifests, then build and push images |
| `vcpe up` | Bring up a deployment from a manifest (alias: `apply`) |
| `vcpe plan` | Show planned changes without applying |
| `vcpe down` | Tear down a named deployment (alias: `destroy`, requires `--force`) |
| `vcpe list` | List known deployments |
| `vcpe manifest list` | Discover and list available manifest files |
| `vcpe manifest build` | Interactive wizard to create or update a manifest |
| `vcpe status` | Show control-plane status for a deployment |
| `vcpe logs` | Show operation timeline and container logs |
| `vcpe config` | Show effective configuration |
| `vcpe state` | Manage persisted control-plane state |
| `vcpe version` | Print the embedded vcpe version |

Run `vcpe <command> --help` for full flag reference.

## Service Types

Each service declares a `type` that selects a registered behavior. The `config`
block is decoded strictly against that type's schema; unknown fields are rejected
before apply.

| Type | Description |
|------|-------------|
| `bng` | Broadband Network Gateway — DHCP, DNS, iptables NAT |
| `gateway` | CPE simulator — WAN DHCP client, LAN bridge, NAT |
| `webpa` | WebPA / WebConfig device-management server |
| `webconfig` | Development-only WebConfig server for Gateway's bundled `webcfg` client |
| `event-sink` | XMiDT webhook consumer; logs matching WRP events as structured JSON |
| `xb10` | XB10 CPE simulator (meta-rdk-container's RDK-B simulator), on a locally imported base (§ XB10) |
| `unity` | Unity home router (`unityd`) as a gateway, on a locally imported base (§ Unity Gateway) |
| `oktopus` | Oktopus USP controller |
| `generic-container` | Arbitrary container with configurable command |

New workloads are added by registering a new service type in the control plane,
not by editing the planner or renderer.

### WebConfig Development Service

`webconfig` supplies Gateway's bundled `webcfg` client with MessagePack
subdocuments from `http://webconfig:9000/api/v1/device/{mac}/config`. It uses
ephemeral in-container SQLite state and has authentication and external
connectors disabled. In place of upstream's Kafka consumer, it registers a
caduceus webhook with the deployment's argus (`/vcpe/webpa-events`) and
records the subdoc status reports devices send as WebPA events: deployed,
or failed with the device's error code. Any device gets the development fixture,
`services/webconfig/server/fixture.json`: it is stored for a device on its
first request, unless subdocs were already stored for it. The fixture is the
set of subdocs a real XB10 received (`privatessid`, `homessid`, `lan`, `wan`,
`webui`, `mesh`, `advsecurity`, `aker`, `xmspeedboost`, `wifimotionsettings`,
`clienttosteeringprofile`), sanitized: SSIDs `vcpe-private`/`vcpe-home`,
passphrase `vcpe-development-only`, locally administered MACs, and no
`hotspot` (operator endpoints). `scripts/webconfig-load-capture` makes such a
fixture from a captured WebConfig response (`--export`), or stores the
sanitized subdocs for a running gateway.

The same container also runs the XConf data service
(`rdkcentral/xconfwebconfig`: firmware, RFC feature control, DCM/log upload
and Telemetry 2.0 settings) on its own single-node Cassandra, which, like
the SQLite store, starts fresh on every container start with vCPE's default
data (`services/webconfig/container/xconf/defaults/*.json`, stored by
`vcpe-xconf-seed` before XConf starts). The defaults give model `SG417DBCT`
(XB10) the RFC features and TR-181 values of a real XB10, made by
`scripts/xconf-rfc-from-capture` from a gateway's RFC store
(`/opt/secure/RFC`): the account ID becomes `1234567890123456789`, the XConf
and Telemetry 2.0 URLs point at `https://xconfwebconfig:9443`, every other
value holding a URL or host name is dropped, and the behavior switches kept
are listed in the file's `_notes` for review. So that the simulator never
reboots itself, `AutoReboot` is turned off and the TR-181 values travel in a
feature that is not `effectiveImmediate` (rfcMgr schedules a
maintenance-window reboot when it changes a value carried by an
`effectiveImmediate` feature, and sets the others at once). Other models get
no RFC data.

The defaults also give `SG417DBCT` DCM settings and a Telemetry 2.0 profile,
written for vCPE (`dcm-t2-xb10.json`): settings re-checked daily, a log
upload repository and a profile of 12 TR-181 values (uptime, CPU, memory,
LAN hosts, Wi-Fi channels and clients) reported every 15 minutes. Both point
at receivers in this container (`services/webconfig/server/uploads.go`), so
nothing goes to an operator service:

* Telemetry 2.0 reports are posted, with the device certificate, to
  `https://xconfwebconfig:9443/vcpe/telemetry`; `GET /vcpe/telemetry`
  (`?limit=N`) lists the latest, newest first.
* Log uploads use the two steps an XB10's uploader uses with S3: it asks
  `https://xconfwebconfig:9443/vcpe/logs/s3` for an upload URL, then PUTs the
  archive there without a client certificate, so those one-time URLs are on
  a separate HTTPS port, 9444. `GET /vcpe/logs` lists the archives and
  `GET /vcpe/logs/<file>` returns one.

The container keeps the latest 200 reports and 20 archives
(`VCPE_TELEMETRY_KEEP`, `VCPE_LOGS_KEEP`), which, like the stores, start
empty with it. There are no firmware defaults: the XB10 simulator has no
firmware download client. The service answers to `xconfwebconfig` as
well as `webconfig`; requests for XConf's paths (`/xconf/`,
`/estbfirmware/`, `/featureControl/`, `/loguploader/`) on port 9000 go to
XConf, so `http://xconfwebconfig:9000/...` reaches it. Its external
integrations (SAT tokens, device, account, tagging and group services) point
at a closed local port. XConf takes a minute or so to start after the
container (its health probe, `xconf`, turns healthy then); until it first
answers, XConf requests wait for it, up to 20 s (`WEBCONFIG_XCONF_WAIT`,
below the gateways' 30 s timeouts), rather than fail, so a gateway started
with the container gets its settings at first boot.

Both services are also served over HTTPS with client certificates on port
9443, for gateways whose clients only fetch over HTTPS with their device
certificate (an XB10's XConf clients). The certificates are a development
PKI made by `scripts/make-dev-pki`: a throwaway CA (its key is discarded), a
server certificate for `webconfig`/`xconfwebconfig` in
`services/webconfig/container/pki/`, and a gateway client certificate
(PKCS#12, password `vcpe-development-only`) in
`services/xb10/container/pki/`, which the xb10 image (`services/xb10`)
installs as its device certificate. Rerunning the script replaces all of
them; both images must then be rebuilt. None of it is a real certificate.

It is only for isolated local development and testing; it MUST NOT be used
as a production deployment pattern.

### XB10

`xb10` runs meta-rdk-container's RDK-B simulator. Its image is
`ghcr.io/gdcs-dev/xb10`, built from `services/xb10/Containerfile` on a local
base, `localhost/rdkb-sim-dev:latest`: the simulator with its SDK, which
meta-rdk-container's `scripts/build-dev-image.sh` makes in Podman from the
image built in the `builder-20.04` container (its README, "Dev image"). The Containerfile adds vCPE's runtime pieces and points WebPA,
WebConfig and XConf at vCPE's services, with the development PKI above as the
device certificate. `vcpe up --manifest manifests/dev/xb10.yaml` builds the
image when it is missing; `manifests/xb10.yaml` pulls a released one.
meta-rdk-container's `scripts/build-vcpe-image.sh` builds the same
Containerfile on another base (`BASE_IMAGE`), such as the plain simulator.
`services/xb10/Containerfile.xb10` is the image on the real XB10 firmware
(`localhost/xb10-dev:latest`) that came before it; no manifest builds it.

The image is released like the others; release with `--backend podman`,
where its base is (the default backend, docker, has none).

### Unity Gateway

`unity` runs Unity's home router, `unityd`, as a gateway: its `wan` leases an
address from the BNG by DHCP, and it bridges its lan ports into its home
network, which it serves with DHCP and DNS (192.168.1.1/24, pool
.100–.249) and NATs to the wan. `manifests/dev/unity.yaml` is a BNG and
Unity as the BPI-R4 has it: three lan ports, the radios' names (`radio0` to
`radio2`, 2.4, 5 and 6 GHz) and the router's SSID (`Unity`), and its time
from the BNG, whose DHCP names its NTP server (`ntp-servers`, option 42). Its
hostname is the XB10's, `Docsis-Gateway`: as the XB10 does when it boots, it
names itself from its RDK-B configuration (utopia's `$hostname`). The OpenWrt
image (`manifests/dev/unity-openwrt.yaml`) keeps the BPI-R4's, `Filogic-GW`. A client joins the SSID on the 5 GHz radio (its
`medium` picks the radio); a wired one may join any lan port.

The image is `ghcr.io/gdcs-dev/unity`, as the other services' are, built from
`services/unity`. Its base, like the XB10's (`localhost/rdkb-sim-dev`), is local:
meta-rdk-container's `unity-container-image` (the xb10 tree), built in the
`builder-20.04` container and imported into Podman as
`localhost/unity-base:latest`:

```bash
podman exec -u stepherg builder-20.04 bash -c 'cd /home/stepherg/projects/xb10 && source meta-rdk-container/scripts/setup-build.sh >/dev/null && bitbake unity-container-image'
podman exec builder-20.04 cat /home/stepherg/projects/xb10/meta-rdk-container/scripts/podman-import.sh | IMAGE=unity-container-image sh
vcpe up --manifest manifests/dev/unity.yaml
```

`vcpe up` builds `ghcr.io/gdcs-dev/unity:dev` from `services/unity` when it is
missing; remove that image to rebuild it after the base or `services/unity`
changes. `manifests/unity.yaml` is the same deployment with every image pulled
(`always-pull`, which pulls even when the image is already local), as
`manifests/xb10.yaml` is the XB10's: it needs no base, once the image is
published.

The image is released like the others: `vcpe stamp` pins its tag, and
`vcpe release` (or `vcpe push`) builds and pushes it. As with the XB10, the
base must be in the image store of the backend that builds it: it is imported
into Podman, so release with `--backend podman` (the default, docker, has no
`localhost/unity-base`). The image holds Unity's binaries, whose recipe is
`LICENSE = "CLOSED"`: check the `ghcr.io/gdcs-dev/unity` package's visibility
before anyone outside the organization can pull it.

- **Interfaces:** each interface's `device` names the Unity port it is: one
  `wan` (DHCP, `defaultRoute`) and up to three of `lan1` to `lan3`. Every
  network it attaches to must be `ipamDriver: none`; Unity addresses its own
  interfaces. Nothing is renamed in the container (netavark removes each
  interface by the name it gave it): `runtime-init-unity` finds each by MAC
  and writes a layer pointing Unity's port at it.
- **Config:** `product` (only `router`, the default, for now; the image holds
  Unity's other products for later roles), `lan` (`ipv4`, `dhcpStart`,
  `dhcpEnd`, `leaseTime`: the home network in place of Unity's default),
  `web` (`port`: Unity's browser UI on the host, below) and `env` (e.g.
  `UNITY_LOG: debug`).
- **Browser UI:** the image's `unity-web` serves Unity's home network
  (`http://192.168.1.1:8080`), which only the deployment's clients reach.
  `config.web: { port: 9090 }` also serves it on the host, at
  `http://localhost:9090`: `runtime-init-unity` runs a second `unity-web`
  (`vcpe-unity-web.service`) in the `vcpe-health` netns, beside
  `vcpe-healthd`, listening on that port, and vCPE publishes it as
  `127.0.0.1:9090:9090`. Pick any free port but 9878 (`vcpe-healthd`'s); the
  same port inside keeps `unity-web`'s Host check, which answers only
  `localhost:<port>` and `127.0.0.1:<port>`. It has no authentication, so it
  is published on the host's loopback only, and a service with `web` has one
  replica. The image needs `unity-web`, which meta-rdk-container's
  `unity-container-image` installs.
- **systemd:** the container runs as the BPI-R4 does: systemd is PID 1 and
  runs `unityd` under `unityd.service`, with bash, busybox's syslog and the
  journal (the units that would act on the Podman machine are masked in the
  image). `runtime-init-unity` prepares the container, then hands PID 1 to
  `/sbin/init`; `unityd.service` takes vCPE's layers and secrets from
  `UNITY_ARGS`. The container has a terminal, so `podman logs` is systemd's
  console, boot and `unityd`'s output, as the board's serial console is.
  `podman exec -it unity-unity-1 bash`, `systemctl status unityd`,
  `journalctl -u unityd`.
- **Health:** Unity's firewall drops input on interfaces it does not manage,
  so the health network is given to a network namespace of its own,
  `vcpe-health` (an ipvlan of the health interface), where `vcpe-healthd`
  serves as `vcpe-healthd.service` (`NetworkNamespacePath=`). Its checks ask `unityd` over its socket: `unityd`, `config` (no
  configuration signal raised, such as a rejected layer), `upstream` (the wan
  holds a lease), `home`, and `wifi` (every BSS up) with radios. Inside the
  container, `unity --socket /run/unity/api.sock get model.upstream wan` shows
  the wan, and `get wifi.bss` and `get wifi.station` the Wi-Fi.
- **Wi-Fi:** `radios` are access points on vCPE's hwsim radios, which vCPE
  attaches after the container starts; `runtime-init-unity` waits for them
  (the startup contract), then points Unity's radios at them and writes their
  channels and SSIDs as a layer of Unity's. Each radio serves one SSID, in VAP
  slot 0: its BSSID is the radio's MAC, the one vCPE's clients expect (Unity
  would give further SSIDs BSSIDs of its own). The VAP's `bridge` names the
  Unity network its clients join, declared in the service's `bridges` (only
  `home`, the router's), and its wireless network must be `wpa2-personal` or
  `wpa3-personal` (Unity serves no open network; on a 6 GHz radio, only
  `wpa3-personal`). `wpa3-personal` is Unity's `wpa3-transition`, the router
  product's mode as on the board: WPA3 with WPA2 beside it, WPA3 alone on
  6 GHz. The passphrase becomes
  Unity's secret `wifi/<network>`. Clients are `generic-container` station
  radios on the same medium and wireless network, as with the gateway.

#### Unity on OpenWrt

`manifests/dev/unity-openwrt.yaml` is the same deployment on OpenWrt: Unity's
`unityd` and `unity-web` as OpenWrt packages, under procd, from the
openwrt-unity feed's source build (OpenWrt 25.12.6 with the BPI-R4's
packages, arm64). Its base is that build's root filesystem tarball, imported
into Podman as `localhost/openwrt-unity:latest` by the feed's
`scripts/podman-import.sh`; the image is `ghcr.io/gdcs-dev/unity-openwrt`,
built from `services/unity/Containerfile.openwrt` (the manifest's
`image.containerfile`) with the same `runtime-init-unity`. Its subnets and
web port (`http://localhost:9091`) differ from `unity.yaml`'s, so both can
run:

```bash
sh ~/projects/rdkb/openwrt-unity/scripts/podman-import.sh
vcpe up --manifest manifests/dev/unity-openwrt.yaml
```

- **procd:** on an OpenWrt image (`/etc/openwrt_release`),
  `runtime-init-unity` writes vCPE's layers and secrets into
  `/etc/config/unityd` (its `layers` list and `secrets` option) in place of
  `UNITY_ARGS`, and `vcpe-healthd` and the host's `unity-web` as procd
  services (`/etc/init.d/vcpe-healthd`, `vcpe-unity-web`, run with
  `ip netns exec vcpe-health`), then hands PID 1 to procd. procd mounts its
  own `/tmp` at boot, and `/var/run/netns` is under it, so the health network
  is read before the hand-over and moved by `/etc/init.d/vcpe-health` at boot
  (`START=15`, before `unityd` at 20). OpenWrt's first boot runs
  `unity-handover stop`: netifd, wpad and sysntpd stay stopped.
- **Layers:** the image's BPI-R4 board layers are replaced by
  `services/unity/container/openwrt` (the container's ports and radios, the
  apps but the front panel's, and the clock left alone). The product is the
  image's router (`config.product: router`).
- **WebPA and WebConfig** run beside it, on the mgmt network, as in
  `xb10.yaml`: Unity's wan reaches them through the BNG, whose DNS names
  `webpa` (and its microservices) and `webconfig`. Unity has no WebPA or
  WebConfig client of its own (TR-181 is outside Unity), so nothing
  registers with them yet.
- **Inside:** `podman exec -it unity-openwrt-unity-1 sh`, `logread -e unityd`,
  `unity get model.upstream wan`, `/etc/init.d/unityd restart`.
  `podman stop` sends SIGUSR2, procd's power-off.

## Network Fields

Networks support optional `driver` (default: `bridge`), `driverOptions` (e.g.
`parent:` for macvlan), and `ipamDriver`. When `ipamDriver: none` is set, Podman
does not assign IPs to containers on that network — container entrypoints assign
IPs from the explicit `interfaces[].ipv4` values in the manifest.

## State Schema Cutover

Persisted state is stamped with `schemaVersion: vcpe.dev/state/v3`. The v2
wireless snapshot shape is incompatible; there is no automatic conversion.
Tear down active deployments with the old binary, then use the v3 binary to
reset and re-stamp the root before applying new manifests:

```bash
controlplane/bin/vcpe state reset
```

## Optional Makefile Wrappers

The top-level Makefile provides optional convenience wrappers. It does not own
or redefine orchestration behavior.

```bash
make help
make build
make release-gate
```

## Troubleshooting

- Inspect resolved control-plane config: `vcpe config show`
- View desired/planned/observed state: `vcpe status --name <deployment> --json`
- View operation context + container logs: `vcpe logs --name <deployment>`

For deeper procedures, see `docs/runbook.md`.
