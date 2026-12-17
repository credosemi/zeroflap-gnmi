#!/usr/bin/env python3
"""Generate the System Overview dashboard: a block diagram of the monitoring stack.

The zf-gnmi server on each switch publishes telemetry over gNMI to an
off-the-shelf open-source telemetry platform: Telegraf -> Prometheus -> Grafana,
with Prometheus' alerts going on to whatever ticketing the site runs.

The gNMI publishers are boxed together on the left, the platform's components
sit inside a rounded outline with labels beside the arrows, and the alerting
branch hangs below Prometheus.

    python deploy/monitoring/grafana/gen/system.py

writes ../dashboards/credo-system.json (as generate.py does, with the rest),
reusing canvas.py. Commit it and regenerate after changing this file; don't
edit the JSON directly.
"""

from common import OUT_CREDO, text_panel, write
from canvas import Canvas, canvas_panel

# The design space is sized to what the panel actually occupies (full width,
# 17 grid rows), so these pixels are close to rendered pixels and the text
# sizes below can be read as the sizes on screen.
W, H = 1600, 640
DASHBOARDS = []

REPO_URL = "https://github.com/credosemi/zeroflap-gnmi"

# Arrows are gray so they show on Grafana's dark background; the publisher
# frame matches its boxes' blue and the platform outline its boxes' green.
BLUE, GREEN = "#0060a0", "#00893c"
AMBER, ALERT = "#ffc000", "#c00000"
ROLE, NAME, TITLE = "#ffff00", "#000000", "#ffffff"
ARROW = "#9aa4b0"
ARROW_W = 3
GNMI_ARROW_SHIFT = 30
GNMI_CAPTION_SIZE = 16
ROLE_TOP_PAD = 12

# Every stacked label (the role lines, the arrow captions, the ticketing
# vendors) is on one pitch, which is as tight as the text boxes go before the
# glyphs touch: a 16px line needs about 19px, and these are 22px apart.
LINE_H, PITCH = 38, 22

# Rows: the four publisher boxes, and the band the platform's boxes sit in.
SWITCHES = ("NVIDIA Cumulus", "NVIDIA Cumulus", "NVIDIA Cumulus", "Arista EOS")
SW_X, SW_W, SW_Y, SW_H, SW_PITCH = 37, 214, 26, 83, 96
PUB_X, PUB_W, PUB_Y, PUB_H = 13, 262, 6, 480
PLAT_X, PLAT_W, PLAT_Y, PLAT_H = 400, 1176, 13, 384
BOX_Y, BOX_H = 90, 269


def stack(c, x, y, w, lines, size, color):
    """Label lines on the shared pitch, each centered in the width given."""
    for i, line in enumerate(lines):
        c.rect(x, y + i * PITCH, w, LINE_H, text=line, size=size, color=color)


def box(c, x, y, w, h, role, name):
    """A platform box: yellow role lines near the top, the component name large
    and dark along the bottom. Returns its index for connect."""
    el = c.rect(x, y, w, h, bg=GREEN, radius=14)
    stack(c, x, y + ROLE_TOP_PAD, w, role, 16, ROLE)
    c.rect(x, y, w, h - 20, text=name, size=24, color=NAME, valign="bottom")
    return el


def diagram():
    c = Canvas(W, H)

    # The publishers, boxed together: the frame is what the feed arrows leave
    # from, so they start at its edge rather than from inside it.
    publishers = c.rect(PUB_X, PUB_Y, PUB_W, PUB_H, border=BLUE, border_width=2, radius=20)
    rows = []
    for i, label in enumerate(SWITCHES):
        y = SW_Y + i * SW_PITCH
        c.rect(SW_X, y, SW_W, SW_H, bg=BLUE, radius=14)
        c.rect(SW_X, y, SW_W, SW_H, text=label, size=18, color=TITLE)
        rows.append(y + SW_H / 2)
    c.rect(SW_X, 422, SW_W, 45, text="gNMI Publishers", size=17, color=ROLE)

    # The platform outline, titled along the top.
    platform = c.rect(PLAT_X, PLAT_Y, PLAT_W, PLAT_H, border=GREEN, border_width=2, radius=40)
    c.rect(PLAT_X, 26, PLAT_W, 45, text="Telemetry Platform", size=24, color=TITLE)

    telegraf = box(c, 432, BOX_Y, 288, BOX_H, ["gNMI Subscriber"], "Telegraf")
    prometheus = box(c, 864, BOX_Y, 352, BOX_H, ["Database", "Query Engine", "Alert Manager"], "Prometheus")
    grafana = box(c, 1312, BOX_Y, 232, BOX_H, ["Visualization"], "Grafana")

    # Two feed arrows stand for the fleet, at the first and third box's height.
    # connect's y is relative to each element's center (1 top, -1 bottom).
    pub_mid, pub_half = PUB_Y + PUB_H / 2, PUB_H / 2
    plat_mid, plat_half = PLAT_Y + PLAT_H / 2, PLAT_H / 2
    for mid in (rows[0] + GNMI_ARROW_SHIFT, rows[2] + GNMI_ARROW_SHIFT):
        c.connect(publishers, (pub_mid - mid) / pub_half, platform, (plat_mid - mid) / plat_half,
                  color=ARROW, width=ARROW_W, direction="forward")
    c.connect(telegraf, 0, prometheus, 0, color=ARROW, width=ARROW_W, direction="forward")
    c.connect(prometheus, 0, grafana, 0, color=ARROW, width=ARROW_W, direction="forward")

    # The gNMI caption sits between its two arrows; the platform's two sit
    # below theirs, which run through the boxes' middles.
    stack(c, 272, 149, 136, ["Streaming", "Telemetry", "over gNMI"], GNMI_CAPTION_SIZE, TITLE)
    stack(c, 704, 243, 176, ["Time Series", "Data Points"], 15, TITLE)
    stack(c, 1192, 243, 144, ["JSON"], 15, TITLE)

    # Prometheus' alerts drop out of the platform to whatever the site runs.
    ticketing = c.rect(832, 486, 416, 122, bg=AMBER, radius=10)
    c.connect(prometheus, -1, ticketing, 1, color=ARROW, width=ARROW_W, direction="forward",
              src_x=0, dst_x=0)
    c.rect(1070, 424, 120, LINE_H, text="Events", size=15, color=TITLE, align="left")
    stack(c, 832, 490, 416, ["Ticketing / Alerting"], 16, ALERT)
    stack(c, 832, 546, 416, ["Jira / ServiceNow", "/ Slack / Email"], 17, NAME)
    return c


def system_overview():
    dash = {
        # Numbered to list first in the main folder.
        "uid": "credo-system", "title": "1 - System Overview", "editable": True, "graphTooltip": 0,
        "schemaVersion": 39, "version": 1, "refresh": "", "timezone": "",
        "time": {"from": "now-1h", "to": "now"},
        "timepicker": {"hidden": True},
        "annotations": {"list": []},
        "links": [{"title": title, "type": "link", "url": f"/d/{uid}", "icon": "dashboard", "keepTime": True} for title, uid in DASHBOARDS],
        "templating": {"list": []},
        "panels": [
            canvas_panel("", 0, 0, 24, 17, diagram(), [], transparent=True),
            # Canvas element links need a one-click mode that varies by Grafana
            # version, so the repo link is a text panel: a plain markdown link,
            # clickable everywhere.
            text_panel(f"Open-Source Repo : [github.com/credosemi/zeroflap-gnmi]({REPO_URL})", 0, 17, 11, 2),
        ],
    }
    return dash


PAGES = [(OUT_CREDO, "credo-system.json", system_overview)]


if __name__ == "__main__":
    write(PAGES)
