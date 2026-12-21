#!/usr/bin/env python3
"""Wall-clock flame graph of the reconciliation handler, by sampling goroutine stacks.

    python perf/flame.py http://localhost:6060 docs/perf/profile-before.svg
Start it just before a run; it samples while the handler goroutine exists. A CPU profile would
not show the time spent waiting on the neighbours."""
import html, re, sys, time, urllib.request, zlib

base, out = sys.argv[1], sys.argv[2]
tree = {"n": 0, "c": {}}
started, seen, deadline = None, 0, time.time() + 120
while time.time() < deadline:
    dump = urllib.request.urlopen(base + "/debug/pprof/goroutine?debug=2").read().decode()
    active = False
    for g in dump.split("\n\n"):
        # the handler itself, or a source-fetch goroutine it started
        if "TriggerJobHandler" not in g:
            continue
        frames = [re.sub(r"\([^()]*\)$", "", l) for l in g.splitlines()[1:]
                  if l and not l.startswith(("\t", "created by"))]
        frames.reverse()
        while frames and "TriggerJobHandler" not in frames[0]:
            frames.pop(0)
        if not frames:
            continue
        active = True
        node = tree
        node["n"] += 1
        for f in frames[:14]:
            node = node["c"].setdefault(f, {"n": 0, "c": {}})
            node["n"] += 1
    if active:
        seen += 1
    elif seen:
        break
    time.sleep(0.05)

W, H, rows = 1200, 17, []
def draw(node, x, depth):
    for name, child in sorted(node["c"].items()):
        w = W * child["n"] / tree["n"]
        if w >= 1:
            rows.append((x, depth, w, name, child["n"]))
            draw(child, x, depth + 1)
        x += w
draw(tree, 0, 0)
top = (max(r[1] for r in rows) + 1) * H + 30
with open(out, "w") as f:
    f.write(f'<svg xmlns="http://www.w3.org/2000/svg" width="{W}" height="{top}" font-family="monospace" font-size="11">'
            f'<rect width="100%" height="100%" fill="white"/><text x="4" y="14">Wall-clock, {tree["n"]} goroutine samples (width = share of samples)</text>')
    for x, d, w, name, n in rows:
        y = top - (d + 1) * H
        label = name.split("/")[-1]
        fill = f"hsl({zlib.crc32(name.encode()) % 50},80%,65%)"
        f.write(f'<g><title>{html.escape(name)} - {100 * n / tree["n"]:.1f}%</title><rect x="{x:.1f}" y="{y}" width="{w - .5:.1f}" height="{H - 1}" fill="{fill}"/>'
                f'<text x="{x + 3:.1f}" y="{y + 12}">{html.escape(label[:int(w / 7)])}</text></g>')
    f.write("</svg>")
def show(node, depth=0):
    for name, c in sorted(node["c"].items(), key=lambda kv: -kv[1]["n"]):
        if c["n"] / tree["n"] > .08 and depth < 4:
            print("  " * depth + f'{100 * c["n"] / tree["n"]:.0f}% {name}')
            show(c, depth + 1)
show(tree)
