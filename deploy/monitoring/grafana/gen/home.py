#!/usr/bin/env python3
"""Home: every switch as a card of port cells, colored and labelled by the
picked metric."""

from common import (
    CELL_EMPTY, LINE, OUT_CREDO, PORTS, SWITCH_URL, TARGETS, UID_HOME, WELL, dashboard,
    link, override, port_xy, query_var, target, write,
)
from canvas import Canvas, canvas_panel
from metrics import METRIC_VAR, MODE_MAPPINGS, MODE_QUERY, SIDE_VAR, worst_dport_targets


def home():
    """One card per switch: worst-dport color per port, Local above Remote."""
    c = Canvas(400, 316)
    # Operation-mode badge (PRD/STG/...), top right. Canvas elements scale with
    # the panel, but `size` (text) and `border.radius` are absolute pixels, so
    # the box has to be drawn big enough that the three-letter label still fits
    # once a repeated card is scaled down -- at 18x16 it was narrower than "STG"
    # renders at size 11, which clipped the text, and radius 8 on a box that
    # short rounded into a circle. 40x20 keeps the label inside at every card
    # width the repeat produces, and radius 6 stays under half the shortest
    # rendered height, so it reads as a pill rather than collapsing to a circle.
    c.rect(348, 6, 40, 20, field="mode", size=11, color="#000000",
           bg=CELL_EMPTY, bg_field="mode", radius=6)
    for ti, tgt in enumerate(TARGETS):
        y0 = ti * 164
        c.rect(0, y0 + 4, 400, 20, text=tgt.title(), size=16)
        c.rect(8, y0 + 28, 384, 104, bg=WELL, radius=4)
        for port in range(1, PORTS + 1):
            col, row = port_xy(port)
            # The value sits on the cell itself, so a
            # port with no data -- and every port under Select Metric -- is blank.
            c.rect(12 + col * 23.5, y0 + 32 + row * 24, 20.5, 21, field=f"v {tgt} {port}", text="", size=13,
                   bg=CELL_EMPTY, bg_field=f"b {tgt} {port}", radius=2)
    # One bar between Local and Remote.
    left, right = c.rect(10, 146, 10, 8), c.rect(380, 146, 10, 8)
    c.connect(left, 0, right, 0, width=1, color=LINE)
    # On top of everything: the whole card opens the switch.
    c.rect(0, 0, 400, 316, links=[link("Open switch", SWITCH_URL)])

    # A down link publishes only link_status -- no rating_score, no metric of any
    # kind -- so max has no series to reduce for that dport and the port takes
    # its healthy dport's band instead. Folding in the link_status band supplies
    # a series exactly where the metric band has none; `or` leaves the metric
    # band alone wherever it already matches. Ungated on purpose: a down link
    # reads critical whichever metric is picked, the default Select Metric
    # included, where a gate on rating_score would hide it.
    bands = (
        'max by (target, port) ('
        '(credo:dc_band:${metric}{source=~"$switch", side="$side"}) or '
        '(credo:dc_band:link_status{source=~"$switch", side="$side"})'
        ')'
    )
    targets = [target("B", bands, "b {{target}} {{port}}"), target("O", MODE_QUERY, "mode")]
    overrides = [override("byName", "mode", mappings=MODE_MAPPINGS)]
    cells, cell_overrides = worst_dport_targets(
        "V", 'source=~"$switch", side="$side"', "v {{target}} {{port}}")
    targets += cells
    overrides += cell_overrides

    # No panel-level links: that draws an icon next to the title, and the
    # whole-card overlay rect above already makes the card itself clickable.
    card = canvas_panel(
        "${switch}", 0, 0, 6, 11, c, targets, {
            "decimals": 0, "unit": "none"}, overrides,
        repeat="switch", repeatDirection="h", maxPerRow=4,
    )
    variables = [query_var("switch", "Switch", "label_values(credo:dc:rating_score, source)",
                           multi=True, include_all=True), METRIC_VAR, SIDE_VAR]
    # Numbered (see telemetry.py): first in the main folder's list.
    dash = dashboard(UID_HOME, "1 - Datacenter", [card], variables)
    # Grafana ties the refresh picker to the time picker, so this also stops
    # the 30s auto-refresh dashboard() sets by default.
    dash["timepicker"] = {"hidden": True}
    return dash


PAGES = [(OUT_CREDO, "home.json", home)]


if __name__ == "__main__":
    write(PAGES)
