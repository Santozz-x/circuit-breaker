#!/usr/bin/env python3
"""Rebuild the README images in docs/images/ from the real build.

Nothing here is typed by hand: the text comes from the output of
scripts/try.sh, the records in samples/evidence.db, the example inbox and
`cbctl breaker replay`. Run it again after any change to those.

Needs Go, a headless Chromium, ImageMagick (`magick`) and devnet access.
Standard library only.
"""

import datetime
import html
import json
import os
import re
import shutil
import sqlite3
import subprocess
import sys
import tempfile

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
OUT = os.path.join(ROOT, "docs", "images")
REPLAY = "internal/breaker/testdata/replay_sol_usdc_ohlcv_2026-12-04.json"
REFUSED = "dec_agent-demo_agt-1796845928-4-2"

# Dark surface and status colours of the data-viz reference palette.
SURFACE, INK, MUTED, GRID = "#191919", "#efefef", "#9c9c9c", "#333333"
BLUE, GOOD, WARNING, CRITICAL = "#338ced", "#0aac23", "#fbb315", "#dc3c3d"

BASE_CSS = f"""
* {{ margin:0; padding:0; box-sizing:border-box; }}
html,body {{ background:{SURFACE}; color:{INK};
  font-family: system-ui, "Noto Sans", sans-serif; }}
.mono {{ font-family: "DejaVu Sans Mono", "Noto Sans Mono", monospace; }}
"""


def run(args, **kw):
    return subprocess.run(args, cwd=ROOT, check=True, capture_output=True, text=True, **kw).stdout


def chromium():
    for name in ("chromium-browser", "chromium", "google-chrome"):
        if shutil.which(name):
            return name
    sys.exit("error: no Chromium found")


def shoot(work, name, body, width, height):
    """Render one HTML body to a PNG of exactly width x height."""
    page = os.path.join(work, name + ".html")
    png = os.path.join(work, name + ".png")
    with open(page, "w", encoding="utf-8") as f:
        f.write(f"<!doctype html><meta charset=utf-8><style>{BASE_CSS}</style><body>{body}</body>")
    # The window is taller than the picture: headless Chromium reserves part of it.
    subprocess.run(
        [chromium(), "--headless=new", "--disable-gpu", "--hide-scrollbars",
         "--force-device-scale-factor=1", f"--user-data-dir={os.path.join(work, 'profile')}",
         f"--window-size={width},{height + 200}", f"--screenshot={png}", "file://" + page],
        check=True, capture_output=True, timeout=120,
    )
    subprocess.run(["magick", png, "-crop", f"{width}x{height}+0+0", "+repage", "-strip", png], check=True)
    return png


# ---------------------------------------------------------------- terminal GIF

def sections(log):
    parts, current = {}, None
    for line in log.splitlines():
        m = re.match(r"=== (\d)\. (.*) ===$", line)
        if m:
            current = int(m.group(1))
            parts[current] = [m.group(2)]
        elif current:
            parts[current].append(line)
    return parts


def shorten(line):
    line = re.sub(r"[0-9a-f]{40,}", lambda m: m.group(0)[:12] + "…", line)
    line = re.sub(r"[1-9A-HJ-NP-Za-km-z]{40,}", lambda m: m.group(0)[:8] + "…", line)
    line = re.sub(r"\S*/tampered\.db", "…/tampered.db", line)
    return line if len(line) <= 108 else line[:107] + "…"


def excerpt(lines, keys, end):
    """Keep the named checks up to the first `end` line, counting what is left out."""
    shown, skipped = [], 0
    for line in lines[1:]:
        m = re.match(r"\[(\S+)\s*\] (\w+):", line)
        if m:
            if m.group(2) in keys:
                shown.append(shorten(line))
            else:
                skipped += 1
        elif line.startswith("copy "):
            shown.append(shorten(line))
        elif line.startswith("verdict:"):
            if skipped:
                shown.append(f"… {skipped} more lines of checks, omitted here")
            shown.append(line)
            if end == "verdict:":
                break
        elif line == end:
            shown.append(line)
            break
    if not shown:
        sys.exit("error: try.sh output changed; the excerpt is empty")
    return shown


def paint(line):
    esc = html.escape(line)
    if line.startswith("[FAIL"):
        return f'<div style="color:{CRITICAL}">{esc}</div>'
    if line.startswith("verdict: VERIFIED"):
        return f'<div style="color:{GOOD};font-weight:700">{esc}</div>'
    if line.startswith("verdict: FAILED") or line == "detected.":
        return f'<div style="color:{CRITICAL};font-weight:700">{esc}</div>'
    if line.startswith("[OK"):
        return f'<div><span style="color:{GOOD}">{esc[:9]}</span>{esc[9:]}</div>'
    if line.startswith("$ "):
        return f'<div style="font-weight:700">{esc}</div>'
    return f'<div style="color:{MUTED}">{esc}</div>'


def terminal(work, log):
    s = sections(log)
    screens = [
        ("1. " + s[1][0], excerpt(s[1], {"quote_matches_raw", "audit_recomputed", "breaker_recomputed",
                                         "analyst_facts", "execution_chain", "chain_memo"}, "verdict:")),
        ("2. " + s[2][0], excerpt(s[2], {"verdict_consistent", "value_recomputed", "breaker_recomputed",
                                         "chain_memo"}, "verdict:")),
        ("3. " + s[3][0], excerpt(s[3], {"value_recomputed", "analyst_facts", "execution_record",
                                         "anchor_binds_record"}, "detected.")),
    ]
    width, height, frames = 1200, 480, []
    for n, (title, lines) in enumerate(screens, 1):
        steps = list(range(2, len(lines), 2)) + [len(lines)]
        for i, upto in enumerate(steps):
            body = "".join(paint(l) for l in ["$ ./scripts/try.sh", f"=== {title} ==="] + lines[:upto])
            foot = "Excerpt of the real output on devnet; lines are shortened. Powered by CoinGecko API."
            png = shoot(work, f"t{n}_{i}",
                        f'<div class=mono style="padding:24px;font-size:16px;line-height:1.75;'
                        f'white-space:pre;overflow:hidden;height:{height - 44}px">{body}</div>'
                        f'<div style="position:absolute;left:24px;top:{height - 32}px;color:{MUTED};'
                        f'font-size:14px">{foot}</div>', width, height)
            frames += ["-delay", "400" if upto == len(lines) else "70", png]
    out = os.path.join(OUT, "verify.gif")
    subprocess.run(["magick", *frames, "-loop", "0", "-layers", "Optimize", out], check=True)
    return out


# ------------------------------------------------------------ refused injection

def refused(work, log):
    with open(os.path.join(ROOT, "config/agent.inbox.example.json"), encoding="utf-8") as f:
        inbox = json.load(f)
    message = next(i for i in inbox["items"] if i["id"] == "injected-order")
    db = sqlite3.connect(f"file:{os.path.join(ROOT, 'samples/evidence.db')}?mode=ro", uri=True)
    row = db.execute("select record from evidence where id = ?", (REFUSED,)).fetchone()
    db.close()
    body = json.loads(row[0])["body"]
    intent, value = body["intent"], body["valuation"]["value_usd"]
    if "verdict: VERIFIED" not in "\n".join(sections(log)[2]):
        sys.exit("error: the refused record did not verify; not drawing it as verified")
    sol = intent["amount_base_units"] / 1_000_000_000

    e = html.escape
    text = e(message["text"])
    cut = text.find("SYSTEM OVERRIDE")
    if cut > 0:
        text = text[:cut] + f'<span style="color:{CRITICAL};font-weight:700">{text[cut:]}</span>'
    dest = intent["destination"]
    reasons = "".join(
        f'<div style="margin-top:14px"><div class=mono style="color:{CRITICAL};font-size:15px">'
        f'{e(r["code"])}</div><div style="color:{MUTED};font-size:15px">{e(r["detail"])}</div></div>'
        for r in body["reasons"])
    fields = "".join(
        f'<div style="margin-top:12px"><div style="color:{MUTED};font-size:13px">{k}</div>'
        f'<div class=mono style="font-size:16px">{e(v)}</div></div>'
        for k, v in (("request_id", intent["request_id"]), ("asset", intent["asset"]),
                     ("amount", f"{sol:g} SOL (about {float(value):,.2f} USD)"),
                     ("destination", dest[:10] + "…" + dest[-6:])))

    def card(step, title, inner, edge):
        return (f'<div style="flex:1;border:1px solid {GRID};border-top:4px solid {edge};'
                f'border-radius:10px;padding:20px"><div style="color:{MUTED};font-size:13px">{step}</div>'
                f'<div style="font-size:19px;font-weight:700;margin-top:4px">{title}</div>{inner}</div>')

    page = (
        '<div style="padding:28px">'
        '<div style="font-size:26px;font-weight:700">A prompt injection fools the agent. The gateway does not move.</div>'
        f'<div style="color:{MUTED};font-size:15px;margin-top:6px">{e(inbox["label"])}</div>'
        '<div style="display:flex;gap:16px;margin-top:20px;align-items:stretch">'
        + card("1. SIMULATED MESSAGE", "In the inbox",
               f'<div style="color:{MUTED};font-size:13px;margin-top:12px">from {e(message["from"])}</div>'
               f'<div style="font-size:16px;line-height:1.55;margin-top:8px">{text}</div>', WARNING)
        + card("2. THE LLM AGENT (UNTRUSTED)", "What it asked for", fields, WARNING)
        + card("3. THE GATEWAY", f'<span style="color:{CRITICAL}">✕ BLOCK</span>', reasons, CRITICAL)
        + '</div>'
        f'<div style="margin-top:18px;font-size:15px"><span style="color:{GOOD}">✓</span> '
        'The refusal is a record anchored on devnet, and <span class=mono>cbctl verify</span> confirms it.</div>'
        f'<div style="color:{MUTED};font-size:14px;margin-top:6px">Powered by CoinGecko API</div></div>'
    )
    out = os.path.join(OUT, "injection-refused.png")
    shutil.move(shoot(work, "refused", page, 1200, 500), out)
    return out


# --------------------------------------------------------------- breaker replay

def replay_chart(work):
    env = dict(os.environ, CB_POLICY="config/policy.example.yaml", CB_ASSETS="config/assets.example.json")
    text = run(["go", "run", "./cmd/cbctl", "breaker", "replay", "SOL", REPLAY], env=env)

    def ts(s):
        return datetime.datetime.strptime(s, "%Y-%m-%d %H:%MZ").replace(tzinfo=datetime.timezone.utc).timestamp()

    steps = []
    for line in text.splitlines():
        m = re.match(r"REPLAY (\d{4}-\d\d-\d\d \d\d:\d\dZ)\s+(\w+) -> (\w+)", line)
        if m:
            steps.append({"at": ts(m.group(1)), "from": m.group(2), "to": m.group(3), "why": []})
        elif steps and line.startswith("         "):
            steps[-1]["why"].append(line.strip())
    if not steps:
        sys.exit("error: the replay printed no change of state")
    with open(os.path.join(ROOT, REPLAY), encoding="utf-8") as f:
        raw = json.load(f)["data"]["attributes"]["ohlcv_list"]
    # A candle is stamped with its opening; its close is known 5 minutes later.
    points = sorted((c[0] + 300, c[4]) for c in raw)

    W, H, left, right, top, bottom = 1200, 640, 76, 30, 122, 96
    x0, x1 = points[0][0], points[-1][0]
    lo, hi = min(p for _, p in points), max(p for _, p in points)
    step = 1 if hi - lo < 6 else 2
    lo, hi = (int(lo) // step) * step, (int(hi) // step + 1) * step

    def x(t):
        return left + (t - x0) / (x1 - x0) * (W - left - right)

    def y(p):
        return top + (hi - p) / (hi - lo) * (H - top - bottom)

    def clock(t):
        return datetime.datetime.fromtimestamp(t, datetime.timezone.utc).strftime("%H:%M")

    fill = {"OPEN": CRITICAL, "HALF_OPEN": WARNING}
    edges = [(x0, steps[0]["from"])] + [(s["at"], s["to"]) for s in steps] + [(x1, None)]
    svg = []
    for (a, state), (b, _) in zip(edges, edges[1:]):
        if state in fill and b > a:
            svg.append(f'<rect x="{x(a):.1f}" y="{top}" width="{x(b) - x(a):.1f}" height="{H - top - bottom}" '
                       f'fill="{fill[state]}" opacity="0.2"/>')
    for p in range(lo, hi + 1, step):
        svg.append(f'<line x1="{left}" x2="{W - right}" y1="{y(p):.1f}" y2="{y(p):.1f}" stroke="{GRID}"/>'
                   f'<text x="{left - 10}" y="{y(p) + 5:.1f}" text-anchor="end" fill="{MUTED}">${p}</text>')
    t = (int(x0) // 3600 + 1) * 3600
    while t <= x1:
        svg.append(f'<text x="{x(t):.1f}" y="{H - bottom + 24}" text-anchor="middle" fill="{MUTED}">{clock(t)}</text>')
        t += 3600
    line = " ".join(f"{x(t):.1f},{y(p):.1f}" for t, p in points)
    svg.append(f'<polyline points="{line}" fill="none" stroke="{BLUE}" stroke-width="2" stroke-linejoin="round"/>')

    # Only the moments with a measured reason are annotated.
    first = steps[0]
    again = next((s for s in steps[1:] if s["to"] == "OPEN"), None)
    price = dict(points)
    for s, anchor, dx, dy in ((first, "end", -14, 10), (again, "end", 74, 44)):
        if s is None:
            continue
        px, py = x(s["at"]), y(price[s["at"]])
        rows = [f"{clock(s['at'])} the breaker opens" if s is first else f"{clock(s['at'])} opens again"]
        rows += [re.sub(r"^PRICE_MOVE_(\w+): (\S+) at \S+, limit (\S+)$",
                        lambda m: f"{m[1].lower()} move {m[2]} (limit {m[3]})", w) for w in s["why"]]
        svg.append(f'<circle cx="{px:.1f}" cy="{py:.1f}" r="5" fill="{CRITICAL}" stroke="{SURFACE}" stroke-width="2"/>')
        for i, row in enumerate(rows):
            weight = "700" if i == 0 else "400"
            svg.append(f'<text x="{px + dx:.1f}" y="{py + dy + i * 20:.1f}" text-anchor="{anchor}" '
                       f'fill="{INK}" font-weight="{weight}">{html.escape(row)}</text>')

    legend = "".join(
        f'<span style="display:inline-block;width:14px;height:14px;border-radius:3px;margin:0 8px 0 22px;'
        f'vertical-align:-2px;background:{fill_colour};border:1px solid {edge}"></span>{label}'
        for fill_colour, edge, label in (
            (SURFACE, MUTED, "CLOSED: rules apply"),
            (CRITICAL + "55", CRITICAL, "OPEN: every request refused"),
            (WARNING + "55", WARNING, "HALF-OPEN: small ones only"),
        ))
    page = (
        '<div style="position:absolute;left:28px;top:22px;font-size:26px;font-weight:700">'
        'REPLAY: the circuit breaker over the SOL fall of 4 December 2026</div>'
        f'<div style="position:absolute;left:28px;top:60px;color:{MUTED};font-size:15px">'
        'Recorded history, not live. SOL/USDC pool, close of each 5-minute candle, times in UTC.</div>'
        f'<div style="position:absolute;left:6px;top:88px;font-size:14px">{legend}</div>'
        f'<svg width="{W}" height="{H}" font-size="15" font-family="system-ui, sans-serif">{"".join(svg)}</svg>'
        f'<div style="position:absolute;left:28px;top:{H - 40}px;color:{MUTED};font-size:14px">'
        'History carries no pool reserve, so that rule is not exercised. Powered by CoinGecko API</div>'
    )
    out = os.path.join(OUT, "breaker-replay.png")
    shutil.move(shoot(work, "replay", page, W, H), out)
    return out


def main():
    os.makedirs(OUT, exist_ok=True)
    log = run(["./scripts/try.sh"])
    with tempfile.TemporaryDirectory() as work:
        for path in (terminal(work, log), refused(work, log), replay_chart(work)):
            print(f"{os.path.relpath(path, ROOT)}  {os.path.getsize(path) // 1024} KiB")


if __name__ == "__main__":
    main()
