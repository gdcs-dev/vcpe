#!/usr/bin/env python3
"""Relay frames between a vfkit virtio-net datagram socket and socket_vmnet.

    vmnet-dgram-relay.py --vmnet /var/run/socket_vmnet.bridged.en10 \
                         --listen ~/.local/share/vcpe-macos/en10.sock

vfkit's `--device virtio-net,unixSocketPath=PATH` sends each Ethernet frame
as one datagram to PATH (after a 4-byte "VFKT" hello). socket_vmnet speaks
QEMU's stream protocol: a 4-byte big-endian length, then the frame. This
relay binds PATH, learns vfkit's address from its first datagram, and copies
frames both ways, so the Podman machine gets a NIC on socket_vmnet's
bridged interface (a physical Ethernet adapter on this Mac).
"""
import argparse
import os
import select
import socket
import struct
import sys
import time

HELLO = b"VFKT"


def connect_vmnet(path):
    while True:
        try:
            s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            s.connect(path)
            s.setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 1 << 20)
            s.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 1 << 20)
            print(f"relay: connected to {path}", flush=True)
            return s
        except OSError as e:
            print(f"relay: {path}: {e}; retrying in 2 s", flush=True)
            time.sleep(2)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--vmnet", required=True, help="socket_vmnet's socket")
    ap.add_argument("--listen", required=True, help="the datagram socket vfkit sends to")
    a = ap.parse_args()
    listen = os.path.expanduser(a.listen)
    os.makedirs(os.path.dirname(listen), exist_ok=True)
    if os.path.exists(listen):
        os.unlink(listen)

    d = socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM)
    d.bind(listen)
    d.setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 1 << 20)
    d.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4 << 20)
    print(f"relay: listening on {listen}", flush=True)

    v = connect_vmnet(a.vmnet)
    buf = b""
    peer = None
    to_vm = to_wire = dropped = 0
    last = time.monotonic()
    while True:
        r, _, _ = select.select([d, v], [], [], 10)
        if d in r:
            frame, addr = d.recvfrom(65536)
            if addr and addr != peer:
                print(f"relay: vfkit at {addr}", flush=True)
                peer = addr
            if frame != HELLO:
                try:
                    v.sendall(struct.pack(">I", len(frame)) + frame)
                    to_wire += 1
                except OSError as e:
                    print(f"relay: vmnet send: {e}; reconnecting", flush=True)
                    v.close()
                    v, buf = connect_vmnet(a.vmnet), b""
        if v in r:
            chunk = v.recv(1 << 16)
            if not chunk:
                print("relay: socket_vmnet closed; reconnecting", flush=True)
                v.close()
                v, buf = connect_vmnet(a.vmnet), b""
                continue
            buf += chunk
            while len(buf) >= 4:
                n = struct.unpack(">I", buf[:4])[0]
                if len(buf) < 4 + n:
                    break
                frame, buf = buf[4:4 + n], buf[4 + n:]
                if peer is None:
                    dropped += 1
                    continue
                try:
                    d.sendto(frame, peer)
                    to_vm += 1
                except OSError:
                    dropped += 1
        now = time.monotonic()
        if now - last >= 60:
            print(f"relay: {to_wire} frames to the wire, {to_vm} to the VM, {dropped} dropped", flush=True)
            last = now


if __name__ == "__main__":
    sys.exit(main())
