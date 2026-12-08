#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""The rig WAG's captive portal (wag.sh; ADR-0056): `wave3-hotspot`'s terms.
A station accepts them and is let onto the Internet for the session (the
owner, 2026-11-17; five minutes since 2026-11-18, wag.conf's SESSION): its
address goes in nft's `accepted` set, which wag.sh's table reads, and
leaves it when the session is up. The same terms and behaviour as
unity-wag's portal (stack/wag/src/portal.rs), on real HTTP with nft's
redirect in front. The page is for a phone's captive sheet: the Wave3OS
mark, large type, one large button (the owner, 2026-11-18).

    python3 portal.py GATEWAY [SESSION_S]
"""

import http.server
import json
import re
import subprocess
import sys

GW = sys.argv[1] if len(sys.argv) > 1 else "10.99.0.1"
SESSION = int(sys.argv[2]) if len(sys.argv) > 2 else 300
BASE = f"http://{GW}"

TERMS = """\
Wave3 Hotspot: terms of use

By using this network you agree:
1. Not to use it for anything unlawful, or to infringe others' rights,
   including copyright.
2. Not to attack, probe, scan or disrupt this network, its users or any
   other system, and not to send spam or malware.
3. Not to try to get around its limits, or to reach other users' devices.
4. That it is offered as it is, with no guarantee of service, speed or
   security: use encryption (HTTPS, a VPN) for anything private.
5. That access may be limited, logged or ended, for misuse or otherwise,
   and that misuse may be reported to the authorities.
"""


# The operating systems' captive-network checks: a known page each fetches
# over plain HTTP, and the answer it takes for "online". While a station is
# captive each is redirected to the terms; once it has accepted, each gets
# its own answer, wherever it was sent. A phone that looked the name up in
# the walled garden still has the portal's address for it right after it
# accepts: answered with the redirect again, iOS kept its sheet open until it
# looked again (the owner, 2026-11-18: "I expected the check box to close
# immediately").
APPLE = "<HTML><HEAD><TITLE>Success</TITLE></HEAD><BODY>Success</BODY></HTML>"
CHECKS = {
    "/hotspot-detect.html": (200, "text/html", APPLE),  # Apple
    "/library/test/success.html": (200, "text/html", APPLE),  # Apple, older
    "/generate_204": (204, "text/plain", ""),  # Android, ChromeOS
    "/gen_204": (204, "text/plain", ""),  # Android
    "/connecttest.txt": (200, "text/plain", "Microsoft Connect Test"),  # Windows 10+
    "/ncsi.txt": (200, "text/plain", "Microsoft NCSI"),  # Windows, older
    "/success.txt": (200, "text/plain", "success\n"),  # Firefox
}


def span(s):
    """A session's length, said: "5 minutes", "1 hour"."""
    for unit, n in (("day", 86400), ("hour", 3600), ("minute", 60)):
        if s >= n and s % n == 0:
            k = s // n
            return f"{k} {unit}{'s' if k != 1 else ''}"
    return f"{s} seconds"


# The Wave3OS mark (assets/brand/wave3os/mark.svg), inline: a walled
# station reaches nothing else.
MARK = """<svg viewBox="14 14 72 72" width="96" height="96" aria-label="Wave3OS" role="img">
<defs><linearGradient id="sky" gradientUnits="userSpaceOnUse" x1="0" y1="0" x2="100" y2="100">
<stop offset="0" stop-color="#53F7E7"/><stop offset=".55" stop-color="#0E9DFF"/><stop offset="1" stop-color="#1747E8"/></linearGradient>
<linearGradient id="sea" gradientUnits="userSpaceOnUse" x1="-70" y1="38" x2="250" y2="169">
<stop offset="0" stop-color="#5140FF"/><stop offset=".6" stop-color="#8E35FF"/><stop offset="1" stop-color="#D78BF8"/></linearGradient>
<clipPath id="disc"><circle cx="50" cy="50" r="36"/></clipPath></defs>
<g clip-path="url(#disc)"><rect width="100" height="100" fill="url(#sky)"/>
<path d="M-30 52C-16 66 -2 66 10 52S36 38 50 52S76 66 90 52S116 38 130 52V100H-30Z" fill="url(#sea)"/></g></svg>"""

STYLE = """<style>
:root{--ink:#0b1b3a;--soft:#4a5878;--bg:#f4f7fd;--card:#fff;--line:#d9e1f0;color-scheme:light dark}
@media (prefers-color-scheme:dark){:root{--ink:#eef3ff;--soft:#a9b6d3;--bg:#0b1020;--card:#151c33;--line:#2a355a}}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--ink);font:20px/1.5 -apple-system,system-ui,"Segoe UI",Roboto,sans-serif;-webkit-text-size-adjust:100%}
main{max-width:560px;margin:0 auto;padding:28px 20px 40px}
main.terms{padding-bottom:230px}
.act{position:fixed;left:0;right:0;bottom:0;background:var(--bg);border-top:1px solid var(--line);padding:14px 20px calc(14px + env(safe-area-inset-bottom))}
.act form{max-width:560px;margin:0 auto}
.act .note{margin:10px 0 0}
header{display:flex;align-items:center;gap:16px;margin-bottom:20px}
h1{font-size:32px;line-height:1.15;margin:0}
h1 small{display:block;font-size:18px;font-weight:500;color:var(--soft);margin-top:4px}
.card{background:var(--card);border:1px solid var(--line);border-radius:18px;padding:20px 22px;margin-bottom:22px}
.card h2{font-size:22px;margin:0 0 10px}
ol{margin:0;padding-left:1.3em}
li{margin:0 0 10px}
.agree{display:flex;align-items:center;gap:16px;padding:14px 18px;border:2px solid var(--line);border-radius:18px;background:var(--card);font-size:22px;font-weight:600;cursor:pointer;margin-bottom:12px}
.agree input{width:36px;height:36px;flex:none;accent-color:#0E9DFF;margin:0}
button{display:block;width:100%;min-height:76px;border:0;border-radius:20px;font-family:inherit;font-size:28px;font-weight:700;line-height:1;color:#fff;background:linear-gradient(135deg,#0E9DFF,#5140FF 60%,#8E35FF);box-shadow:0 8px 24px rgba(81,64,255,.35);cursor:pointer}
button:disabled{opacity:.45;box-shadow:none}
.note{color:var(--soft);font-size:18px;text-align:center;margin-top:16px}
.done{text-align:center;padding-top:40px}
.done svg{width:140px;height:140px}
.done h1{margin:20px 0 10px}
</style>"""


def page(body, cls="", after=""):
    return ("<!doctype html><html lang=en><head><meta charset=utf-8>"
            "<meta name=viewport content='width=device-width,initial-scale=1,viewport-fit=cover'>"
            f"<title>Wave3 Hotspot</title>{STYLE}</head><body><main class='{cls}'>{body}</main>{after}</body></html>")


def terms_page():
    # TERMS' numbered clauses, each joined onto one line.
    items = "".join(f"<li>{' '.join(c.split())}</li>" for c in re.findall(r"^\d\. (.*(?:\n {3}.*)*)", TERMS, re.M))
    # The box and the button stay at the foot of the screen, in reach
    # however far the terms scroll.
    return page(
        f"<header>{MARK}<h1>Wave3 Hotspot<small>Free Wi-Fi: accept the terms to go online</small></h1></header>"
        f"<section class=card><h2>Terms of use</h2><p>By using this network you agree:</p><ol>{items}</ol></section>",
        "terms",
        "<div class=act><form method=post action=/accept>"
        "<label class=agree><input type=checkbox name=accept value=yes required id=ok> I accept these terms</label>"
        "<button id=go disabled>Go online</button>"
        f"<p class=note>Access lasts {span(SESSION)}, then you accept again.</p></form></div>"
        "<script>var c=document.getElementById('ok'),b=document.getElementById('go');"
        "b.disabled=!c.checked;c.onchange=function(){b.disabled=!c.checked}</script>")


def online_page(thanks):
    return page(
        f"<div class=done>{MARK}<h1>{'Thank you. ' if thanks else ''}You are online.</h1>"
        f"<p class=note>For {span(SESSION)} from accepting; then this page asks again.</p></div>")


def accepted(ip):
    r = subprocess.run(["nft", "get", "element", "ip", "wag", "accepted", "{", ip, "}"], capture_output=True)
    return r.returncode == 0


class Portal(http.server.BaseHTTPRequestHandler):
    def reply(self, status, kind, body, extra=()):
        b = body.encode()
        self.send_response(status)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(b)))
        self.send_header("Cache-Control", "no-store")
        for k, v in extra:
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(b)

    def to_portal(self):
        return self.headers.get("Host", GW).split(":")[0] == GW

    def do_GET(self):
        ip = self.client_address[0]
        captive = not accepted(ip)
        check = CHECKS.get(self.path.split("?")[0])
        if check and not captive:
            return self.reply(*check)
        if check or not self.to_portal():
            # Any other web page, asked for before the terms: redirected.
            return self.reply(302, "text/plain", "the terms first\n", [("Location", f"{BASE}/terms")])
        if self.path == "/api":
            return self.reply(200, "application/captive+json", json.dumps({"captive": captive, "user-portal-url": f"{BASE}/terms"}))
        if captive:
            return self.reply(200, "text/html; charset=utf-8", terms_page())
        self.reply(200, "text/html; charset=utf-8", online_page(False))

    def do_POST(self):
        ip = self.client_address[0]
        n = int(self.headers.get("Content-Length", "0") or 0)
        body = self.rfile.read(n).decode(errors="replace")
        if self.path != "/accept":
            return self.reply(404, "text/plain", "not found\n")
        if "accept=yes" not in body.split("&"):
            return self.reply(303, "text/plain", "the terms must be accepted\n", [("Location", f"{BASE}/terms")])
        # A new session each time: an element already in the set keeps its
        # old timeout on a repeated add.
        subprocess.run(["nft", "delete", "element", "ip", "wag", "accepted", "{", ip, "}"], capture_output=True)
        subprocess.run(["nft", "add", "element", "ip", "wag", "accepted", "{", ip, "}"], check=False)
        print(f"WAG portal: {self.log_date_time_string()} {ip} accepted the terms, for {span(SESSION)}", flush=True)
        self.reply(200, "text/html; charset=utf-8", online_page(True))

    def log_message(self, fmt, *args):
        print(f"WAG portal: {self.log_date_time_string()} {self.client_address[0]} " + fmt % args, flush=True)


# The gateway's address alone: in vcpe's BNG, apache holds port 80 on the
# BNG's own addresses, so the wildcard is taken. The nft table sends the
# walled garden's port 80 here.
http.server.ThreadingHTTPServer((GW, 80), Portal).serve_forever()
