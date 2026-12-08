#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""The rig ISP's web services (from unity-os tools/linux-peer/isp, run in
vCPE by the BNG's isp-lab sidecar), each one able to degrade (board.md § The
rig's ISP; tools/board/webfaults.py): what a device behind the board
reaches on the Internet, made here so a fault is ours to set and the board's
passive timings (ctl timings) can be checked against it.

    services.py serve                 the addresses, the TLS servers and the DNS server
    services.py fault SVC delay MS    the service's packets to the board MS late (netem)
    services.py fault SVC jitter MS   ± MS on that delay (netem)
    services.py fault SVC loss PCT    PCT% of them lost on the way back (netem)
    services.py fault SVC inloss PCT  PCT% of the board's packets to it lost (nft)
    services.py fault SVC rate KBIT   its packets to the board at KBIT kbit/s (netem)
    services.py fault SVC mtu BYTES   its packets over BYTES dropped (a PMTU black hole)
    services.py fault SVC refuse      its TCP answered with a reset
    services.py fault SVC drop        nothing to or from it answered
    services.py fault SVC stall MS    its TLS server waits MS before its ServerHello
    services.py fault SVC alert       its TLS server answers the ClientHello with an alert
    services.py fault SVC hang        its TLS server never answers the ClientHello
    services.py fault SVC reset       the connection accepted, then reset before the ServerHello
    services.py fault SVC ttfb MS     the HTTP answer MS after the request (time to first byte)
    services.py fault SVC size BYTES  the HTTP answer's body (default 2)
    services.py dns NAME delay MS|servfail|nxdomain|drop|ok
    services.py dnsserver 53|54 delay MS|servfail|drop|refuse|ok
                                      the primary (.53) or secondary (.54) as a whole;
                                      refuse: ICMP port unreachable
    services.py clear                 every fault off, the qdisc removed
    services.py show

A service SVC is 1..40 at 10.42.1.SVC, port 443, named sSVC.test (delay,
jitter, loss and rate on 1..15 only, netem's bands); the DNS
server is 10.42.1.53, the secondary 10.42.1.54 (dnsmasq on the link forwards .test
to both, the primary first).
Netem sits on isp0's egress, toward the board: the board times a SYN
out to its SYN-ACK back, so the delay has to be past it. The qdisc is
added at the first delay or loss and removed by `clear`, so iperf3
through the ISP runs with none.
"""

import json
import os
import socket
import ssl
import struct
import subprocess
import sys
import threading
import time

SERVICES = range(1, 41)
# Those netem can slow (a prio's 16 bands, the first for the rest).
NETEM = range(1, 16)
# The primary and the secondary DNS servers.
DNS_ADDRS = ("10.42.1.53", "10.42.1.54")
STATE = "/tmp/svc.json"
# In vCPE (services/bng/lab), the BNG's access device and a certificate
# made at the sidecar's start; in unity-os's ISP VM, isp0 and /isp/svc.pem.
PEM = os.environ.get("LAB_PEM", "/isp/svc.pem")
DEV = os.environ.get("LAB_DEV", "isp0")


def addr(svc):
    return f"10.42.1.{svc}"


def load():
    try:
        with open(STATE) as f:
            return json.load(f)
    except (OSError, ValueError):
        return {"svc": {}, "dns": {}, "dnssrv": {}, "qdisc": False}


def save(st):
    tmp = STATE + ".tmp"
    with open(tmp, "w") as f:
        json.dump(st, f)
    os.replace(tmp, STATE)


def sh(*cmd, check=False):
    try:
        r = subprocess.run(cmd, capture_output=True, text=True)
    except FileNotFoundError:
        # A container has no modprobe: the kernel loads the qdisc and nft
        # modules itself on first use.
        r = subprocess.CompletedProcess(cmd, 127, "", f"{cmd[0]}: not found")
    if check and r.returncode:
        raise SystemExit(f"svc: {' '.join(cmd)}: {r.stderr.strip()}")
    return r


# --- the servers ---------------------------------------------------------

def tls_server(svc):
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(PEM)
    s = socket.socket()
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind((addr(svc), 443))
    s.listen(64)
    while True:
        c, _ = s.accept()
        threading.Thread(target=tls_one, args=(ctx, svc, c), daemon=True).start()


def tls_one(ctx, svc, c):
    f = load()["svc"].get(str(svc), {})
    try:
        c.settimeout(30)
        if f.get("reset"):
            # Accepted, then a reset: SO_LINGER 0 makes close an RST.
            c.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
            c.recv(4096)
            c.close()
            return
        if f.get("hang"):
            c.recv(4096)
            time.sleep(25)
            c.close()
            return
        if f.get("alert"):
            # The ClientHello read, a fatal handshake_failure (40) back.
            c.recv(4096)
            c.sendall(bytes([21, 3, 3, 0, 2, 2, 40]))
            c.close()
            return
        if f.get("stall"):
            # The ClientHello is in; the ServerHello waits.
            time.sleep(f["stall"] / 1000)
        t = ctx.wrap_socket(c, server_side=True)
        t.recv(4096)
        if f.get("ttfb"):
            time.sleep(f["ttfb"] / 1000)
        body = b"o" * f.get("size", 2)
        t.sendall(b"HTTP/1.1 200 OK\r\ncontent-length: %d\r\nconnection: close\r\n\r\n" % len(body) + body)
        t.close()
    except (OSError, ssl.SSLError):
        c.close()


def dns_server(a):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind((a, 53))
    srv = a.rsplit(".", 1)[1]
    while True:
        q, peer = s.recvfrom(1500)
        threading.Thread(target=dns_one, args=(s, q, peer, srv), daemon=True).start()


def qname(q):
    i, labels = 12, []
    while i < len(q) and q[i]:
        labels.append(q[i + 1:i + 1 + q[i]].decode(errors="replace"))
        i += 1 + q[i]
    return ".".join(labels).lower(), i + 5


def dns_one(s, q, peer, srv="53"):
    if len(q) < 17:
        return
    name, end = qname(q)
    st = load()
    # The server's own fault first, then the name's.
    how = st.get("dnssrv", {}).get(srv, "ok")
    if how == "ok":
        how = st["dns"].get(name, "ok")
    if how == "drop":
        return
    if how.startswith("delay "):
        time.sleep(int(how.split()[1]) / 1000)
    rcode = {"servfail": 2, "nxdomain": 3}.get(how, 0)
    svc = name.split(".")[0][1:]
    known = name.endswith(".test") and svc.isdigit() and int(svc) in SERVICES
    if rcode == 0 and not known:
        rcode = 3
    qtype = struct.unpack("!H", q[end - 4:end - 2])[0]
    answer = rcode == 0 and qtype == 1
    hdr = q[:2] + struct.pack("!HHHHH", 0x8180 | rcode, 1, int(answer), 0, 0)
    out = hdr + q[12:end]
    if answer:
        out += b"\xc0\x0c" + struct.pack("!HHIH", 1, 1, 30, 4) + socket.inet_aton(addr(int(svc)))
    s.sendto(out, peer)


def serve():
    for svc in SERVICES:
        sh("ip", "addr", "add", f"{addr(svc)}/32", "dev", "lo")
    for a in DNS_ADDRS:
        sh("ip", "addr", "add", f"{a}/32", "dev", "lo")
    save({"svc": {}, "dns": {}, "dnssrv": {}, "qdisc": False})
    for m in ("sch_prio", "sch_netem", "cls_u32", "nft_reject", "nft_reject_inet"):
        sh("modprobe", "-q", m)
    sh("nft", "add", "table", "ip", "svc")
    sh("nft", "add", "chain", "ip", "svc", "in", "{ type filter hook input priority 0; }")
    sh("nft", "add", "chain", "ip", "svc", "out", "{ type filter hook output priority 0; }")
    for svc in SERVICES:
        threading.Thread(target=tls_server, args=(svc,), daemon=True).start()
    for a in DNS_ADDRS:
        threading.Thread(target=dns_server, args=(a,), daemon=True).start()
    print(f"ISP svc: 10.42.1.1-{SERVICES[-1]}:443 (sN.test), DNS on {' and '.join(DNS_ADDRS)}", flush=True)
    while True:
        time.sleep(3600)


# --- the faults ----------------------------------------------------------

def qdisc(st):
    """isp0's egress as a prio of 16 bands, band 1 (all but the services)
    plain, each service's own band a netem. tc reads a class's minor and
    a handle in hex: 1:11 is the 17th band, so they are written in hex."""
    if st["qdisc"]:
        return
    sh("tc", "qdisc", "del", "dev", DEV, "root")
    sh("tc", "qdisc", "add", "dev", DEV, "root", "handle", "1:", "prio", "bands", "16",
       "priomap", *(["0"] * 16), check=True)
    for svc in NETEM:
        sh("tc", "qdisc", "add", "dev", DEV, "parent", f"1:{svc + 1:x}", "handle", f"{svc + 10:x}:", "netem", "delay", "0ms", check=True)
        sh("tc", "filter", "add", "dev", DEV, "parent", "1:", "protocol", "ip", "prio", "1", "u32",
           "match", "ip", "src", f"{addr(svc)}/32", "flowid", f"1:{svc + 1:x}", check=True)
    st["qdisc"] = True


def netem(svc, f):
    args = ["delay", f"{f.get('delay', 0)}ms"]
    if f.get("jitter"):
        args += [f"{f['jitter']}ms", "distribution", "normal"]
    if f.get("loss"):
        args += ["loss", f"{f['loss']}%"]
    if f.get("rate"):
        args += ["rate", f"{f['rate']}kbit"]
    sh("tc", "qdisc", "change", "dev", DEV, "parent", f"1:{svc + 1:x}", "handle", f"{svc + 10:x}:", "netem", *args, check=True)


def nft_rules(st):
    sh("nft", "flush", "chain", "ip", "svc", "in")
    sh("nft", "flush", "chain", "ip", "svc", "out")
    for srv, how in st.get("dnssrv", {}).items():
        if how == "refuse":
            sh("nft", "add", "rule", "ip", "svc", "in", "ip", "daddr", f"10.42.1.{srv}", "udp", "dport", "53",
               "reject", "with", "icmp", "type", "port-unreachable", check=True)
    for k, f in st["svc"].items():
        a = addr(int(k))
        if f.get("drop"):
            sh("nft", "add", "rule", "ip", "svc", "in", "ip", "daddr", a, "drop", check=True)
        elif f.get("refuse"):
            sh("nft", "add", "rule", "ip", "svc", "in", "ip", "daddr", a, "tcp", "dport", "443", "reject", "with", "tcp", "reset", check=True)
        if f.get("inloss"):
            sh("nft", "add", "rule", "ip", "svc", "in", "ip", "daddr", a, "numgen", "random", "mod", "100", "<", str(f["inloss"]), "drop", check=True)
        if f.get("mtu"):
            # No ICMP back either: the black hole a PMTU fault makes.
            sh("nft", "add", "rule", "ip", "svc", "out", "ip", "saddr", a, "meta", "length", ">", str(f["mtu"]), "drop", check=True)


def fault(svc, what, val):
    st = load()
    f = st["svc"].setdefault(str(svc), {})
    if what in ("delay", "jitter", "loss", "rate"):
        if svc not in NETEM:
            raise SystemExit(f"svc: {what} on 1..{NETEM[-1]} only")
        qdisc(st)
        f[what] = int(val)
        netem(svc, f)
    elif what in ("refuse", "drop"):
        f[what] = True
        nft_rules(st)
    elif what in ("inloss", "mtu"):
        f[what] = int(val)
        nft_rules(st)
    elif what in ("alert", "hang", "reset"):
        f[what] = True
    elif what in ("stall", "ttfb", "size"):
        f[what] = int(val)
    else:
        raise SystemExit(f"svc: no fault {what}")
    save(st)


def clear():
    st = load()
    if st["qdisc"]:
        sh("tc", "qdisc", "del", "dev", DEV, "root")
    st = {"svc": {}, "dns": {}, "dnssrv": {}, "qdisc": False}
    nft_rules(st)
    save(st)


def main(argv):
    w = argv[:1]
    if w == ["serve"]:
        return serve()
    if w == ["fault"] and len(argv) >= 3:
        fault(int(argv[1]), argv[2], argv[3] if len(argv) > 3 else None)
    elif w == ["dns"] and len(argv) >= 3:
        st = load()
        st["dns"][argv[1].lower()] = " ".join(argv[2:])
        save(st)
    elif w == ["dnsserver"] and len(argv) >= 3 and argv[1] in ("53", "54"):
        st = load()
        st.setdefault("dnssrv", {})[argv[1]] = " ".join(argv[2:])
        nft_rules(st)
        save(st)
    elif w == ["clear"]:
        clear()
    elif w != ["show"]:
        print(__doc__.strip().split("\n\n")[1])
        return
    print(json.dumps(load()))


if __name__ == "__main__":
    main(sys.argv[1:])
