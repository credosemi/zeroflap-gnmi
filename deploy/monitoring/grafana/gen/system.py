#!/usr/bin/env python3
"""Generate the System Overview dashboard: a block diagram of the monitoring stack.

The zf-gnmi server on each switch publishes telemetry over gNMI to an
off-the-shelf open-source telemetry platform: Telegraf -> Prometheus -> Grafana.
The layout follows the "gNMI-Prometheus Block Diagram" slide: blue publisher
boxes on the left, green platform boxes inside a rounded outline, yellow role
text over a dark component name, labels beside the arrows.

    python zf-gnmi/deploy/monitoring/grafana/gen/system.py

writes ../dashboards/credo-system.json (as generate.py does, with the rest),
reusing canvas.py. Commit it and regenerate after changing this file; don't
edit the JSON directly.
"""

from common import OUT_CREDO, write
from canvas import Canvas, canvas_panel

W, H = 1290, 330
DASHBOARDS = []

# The slide's palette. Its navy arrows vanish on Grafana's dark background, so
# they take a lighter blue; the platform outline is the boxes' green.
BLUE, GREEN = "#0060a0", "#00893c"
ROLE, NAME, DETAIL = "#ffff00", "#000000", "#e6f6ec"
ACCENT = "#5b8fd6"
TITLE = "#ffffff"
# Canvas draws a connection's arrowhead 10 stroke widths long (an SVG marker in
# strokeWidth units), past which the shaft is hidden; labels center on the
# shaft, not the whole gap.
ARROW_W = 4
ARROW_HEAD = 10 * ARROW_W


def card(c, x, y, w, h, bg, role, name, details=(), name_h=32, name_size=23):
    """A slide-style box: role lines in yellow at the top, the component name
    large and dark at the bottom, optional detail lines in between. Returns
    the background's index for connect. name_h is the height the name may
    wrap into; Canvas wraps long text, so a two-line name needs about 56. The
    name sits on the bottom of that area, so a one-line name in a two-line
    area still lines up with the box's bottom edge."""
    el = c.rect(x, y, w, h, bg=bg, radius=18)
    for i, line in enumerate(role):
        c.rect(x + 8, y + 10 + i * 24, w - 16,
               24, text=line, size=19, color=ROLE)
    top = y + 14 + len(role) * 24
    for i, line in enumerate(details):
        c.rect(x + 10, top + i * 16, w - 20, 16,
               text=line, size=12, color=DETAIL)
    c.rect(x + 8, y + h - 10 - name_h, w - 16,
           name_h, text=name, size=name_size, color=NAME, valign="bottom")
    return el


def label(c, x, y, w, lines):
    """Arrow label: lines stacked from y, centered in a gap w wide."""
    for i, line in enumerate(lines):
        c.rect(x, y + i * 19, w, 19, text=line, size=15, color=TITLE)


def diagram():
    c = Canvas(W, H)

    # Publishers: two boxes stand for the fleet, with a vertical ellipsis
    # between them for any number more.
    sx, sw, sh = 20, 210, 120
    switch_y = (20, 190)
    switches = [card(c, sx, y, sw, sh, BLUE, ["gNMI Server", "(Publisher)"], "NVIDIA Cumulus Switch", name_h=56)
                for y in switch_y]
    gap_top = switch_y[0] + sh
    c.rect(sx, gap_top, sw, switch_y[1] -
           gap_top, text="⋮", size=34, color=TITLE)

    # The platform outline, with its title along the bottom.
    px, py, pw, ph = 330, 10, 940, 310
    platform = c.rect(px, py, pw, ph, border=GREEN, border_width=2, radius=40)
    c.rect(px, py + ph - 50, pw, 36,
           text="Telemetry Platform", size=28, color=TITLE)

    # Gaps of 141 leave each arrow a ~100 shaft past its head for the labels.
    by, bh, bw = 40, 210, 206
    col_x = (350, 697, 1044)
    telegraf = card(c, col_x[0], by, bw, bh, GREEN, [
                    "gNMI Collector", "(Subscriber)"], "Telegraf", [], name_h=40, name_size=30)
    prometheus = card(c, col_x[1], by, bw, bh, GREEN, [
                      "Database", "Query Engine", "Alert Manager"], "Prometheus", [], name_h=40, name_size=30)
    grafana = card(c, col_x[2], by, bw, bh, GREEN,
                   ["Visualization"], "Grafana", name_h=40, name_size=30)

    # Switch arrows run straight across to the outline's edge. connect's y is
    # relative to each element's center (1 top, -1 bottom).
    p_mid, p_half = py + ph / 2, ph / 2
    for el, y in zip(switches, switch_y):
        mid = y + sh / 2
        c.connect(el, 0, platform, (p_mid - mid) / p_half,
                  color=ACCENT, width=ARROW_W, direction="forward")
    label(c, sx + sw, p_mid - 28, px - sx - sw,
          ["Streaming", "Telemetry", "over gNMI"])

    c.connect(telegraf, 0, prometheus, 0, color=ACCENT,
              width=ARROW_W, direction="forward")
    c.connect(prometheus, 0, grafana, 0, color=ACCENT,
              width=ARROW_W, direction="forward")
    # Labels go under the arrows, which run through the boxes' middles,
    # centered on the shaft (the gap less the arrowhead).
    mid = by + bh / 2
    shaft = col_x[1] - (col_x[0] + bw) - ARROW_HEAD
    for left, lines in ((col_x[0] + bw, ["Time Series", "Data Points"]), (col_x[1] + bw, ["JSON"])):
        label(c, left, mid + 10, shaft, lines)
    return c


def system_overview():
    panel = canvas_panel("", 0, 0, 24, 11, diagram(), [], transparent=True)
    dash = {
        # Numbered to list last in the main folder (see telemetry.py).
        "uid": "credo-system", "title": "6 - System Overview", "editable": True, "graphTooltip": 0,
        "schemaVersion": 39, "version": 1, "refresh": "", "timezone": "",
        "time": {"from": "now-1h", "to": "now"},
        "timepicker": {"hidden": True},
        "annotations": {"list": []},
        "links": [{"title": title, "type": "link", "url": f"/d/{uid}", "icon": "dashboard", "keepTime": True} for title, uid in DASHBOARDS],
        "templating": {"list": []},
        "panels": [panel],
    }
    return dash


PAGES = [(OUT_CREDO, "credo-system.json", system_overview)]


if __name__ == "__main__":
    write(PAGES)
