#!/usr/bin/env python3
"""Datacenter: one switch, its local and remote port grids and the cumulative
trends."""

from common import (
    CARD, CELL_EMPTY, DPORTS, ORANGE, OUT_MISC, PORTS, RED, UID_HOME, UID_SWITCH, WELL, capitalized,
    color, custom_var, dashboard, link, next_id, port_url, port_xy, target, text_panel, write,
)
from canvas import Canvas, canvas_panel
from charts import timeseries, trend_header
from metrics import METRIC_VAR, SIDE_VAR, SWITCH_VAR, metric_overrides, metric_targets, mode_stat

# The Aggregation dropdown on the trends (no Total: the Link Flaps card is
# always a total). The variable holds the index, which the trend queries gate on.
AGGREGATIONS = ("Median", "Mean", "Min", "Max")
# How much of each point's window Min and Max look at (see agg_targets). Median
# and Mean read the instant instead: they land within a few tenths of a percent
# of windowed numbers either way, and a windowed quantile is the costly one to
# compute.
TREND_WINDOW = "5m"


def port_grid(tgt, y):
    """64 port boxes, two dport cells each, colored by band and labeled with the value."""
    c = Canvas(1600, 300)
    c.rect(4, 4, 1592, 292, bg=WELL, radius=6)
    for port in range(1, PORTS + 1):
        col, row = port_xy(port)
        bx, by, bw, bh = 12 + col * 99, 14 + row * 71, 91, 58
        c.rect(bx, by, bw, bh, bg=CARD, border="#cfcfcf", border_width=1, radius=4, links=[link(f"Port {port}", port_url(port, 0, tgt))])
        cw = (bw - 15) / 2
        for d in DPORTS:
            # Blank, not "-", when the value is missing: an empty cell is already
            # gray, and Select Metric labels none of them.
            c.rect(bx + 5 + d * (cw + 5), by + 8, cw, bh - 13, field=f"v {port} {d}", text="", size=15,
                   bg=CELL_EMPTY, bg_field=f"b {port} {d}", radius=3, links=[link(f"Port {port} / dport {d}", port_url(port, d, tgt))])
        c.rect(bx - 5, by - 7, 16, 16, text=str(port), size=9, color="#000000", bg="#f0f0f0", radius=8, links=[link(f"Port {port}", port_url(port, 0, tgt))])

    sel = f'source=~"$switch", side="$side", target="{tgt}"'
    # A down dport publishes only link_status -- no rating_score, no metric of
    # any kind -- so the metric band has no series for its cell and the cell
    # stays blank gray, reading as "no data" rather than as a dead link.
    # Folding in the link_status band supplies a series exactly where the metric
    # band has none; `or` leaves the metric band alone wherever it matches.
    # Ungated, to match home.py: a down dport reads critical whichever metric is
    # picked, the default Select Metric included.
    bands = (f'(credo:dc_band:${{metric}}{{{sel}}}) or '
             f'(credo:dc_band:link_status{{{sel}}})')
    targets = [target("B", bands, "b {{port}} {{id}}")] + metric_targets("V", sel, "v {{port}} {{id}}")
    return canvas_panel(tgt.title(), 0, y, 24, 10, c, targets, {"decimals": 0, "unit": "none"}, metric_overrides("V"))


def trends(y):
    sel = 'source=~"$switch", target="$trend_target"'

    def agg_targets(field, group, legend, ref="A", geomean=False):
        """One query per Aggregation option; only the selected one returns data.

        A switch's links collapse with median, mean, min or max, and a field
        spanning orders of magnitude (BER) takes the geometric mean so one bad
        link can't drag the mean to itself.
        PromQL takes its aggregation from the query rather than an argument, so
        each option is written out and gated on $agg -- which keeps every query
        valid whichever option is chosen, and costs about 50 ms for the ones
        that return nothing.
        """
        # rating_score's lowest_rating_category label churn can briefly fan a
        # link into parallel series; read the pre-collapsed recording rule and
        # keep the minimum so 0s are not masked by healthier copies.
        series = "credo:dc:rating_score" if field == "rating_score" else f"credo_telemetry_{field}"
        collapse = "min" if field == "rating_score" else "max"
        inner = f"{collapse} by (source, interface, id, side, target) ({series}{{{sel}}})"
        out = []
        for i, name in enumerate(AGGREGATIONS):
            if name in ("Min", "Max"):
                # Over the window each point covers, not the instant it lands on:
                # reading single samples steps straight over the excursions these two exist to show. A
                # window this size costs a fraction of tiling the whole step,
                # which at a month and 10-second samples is every sample there is.
                fn = name.lower()
                body = f"{fn} {group}({fn}_over_time({series}{{{sel}}}[{TREND_WINDOW}]))"
            elif name == "Mean":
                body = f"exp(avg {group}(ln({inner})))" if geomean else f"avg {group}({inner})"
            else:
                body = f"quantile {group}(0.5, {inner})"
            out.append(target(f"{ref}{i}", f"{body} and on() (vector($agg) == bool {i}) == 1", legend, instant=False))
        return out

    def by_side(field, geomean=False):
        return agg_targets(field, "by (side) ", "{{side}}", geomean=geomean)

    def overall(field, legend="current", ref="A"):
        return agg_targets(field, "", legend, ref=ref)

    def sides(host, media):
        return [color("host", host), color("media", media)]

    # One card per metric: its lines' current values across the top and the
    # chart under them.
    flaps = [target("A", f"sum by (side) (max by (source, interface, id, side, target) (credo_telemetry_link_down_counter{{{sel}}}))", "{{side}}", instant=False)]
    cards = [
        ("Rating Score", by_side("rating_score"), "none", 0, sides("#7e57c2", "#b39ddb"), {"soft_max": 100, "min": 0}),
        ("Temperature (°C)", overall("temperature"), "celsius", 1, [color("current", ORANGE)], {"soft_min": 20, "soft_max": 60}),
        ("Pre-FEC BER", by_side("pre_fec_ber", geomean=True), "sci", 2, sides("#26a69a", "#80cbc4"),
         {"log": True, "soft_min": 1e-8, "soft_max": 1e-5}),
        ("FEC Bin", by_side("fec_bin_max"), "none", 1, sides("#ffd54f", "#fff59d"), {"soft_max": 10, "min": 0}),
        ("SNR (dB)", by_side("snr"), "dB", 1, sides("#ab47bc", "#ce93d8"), {"soft_min": 0, "soft_max": 30}),
        ("MPI", overall("mpi"), "none", 2, [color("current", "#26c6da")], {"soft_min": 0, "soft_max": 1}),
        ("Optical Rx Power (dBm)", overall("optical_rx_power_min", "rx min") + overall("optical_rx_power_max", "rx max", "B"),
         "dBm", 2, [color("rx min", "#66bb6a"), color("rx max", "#a5d6a7")], {"soft_min": 0, "soft_max": 3}),
        # Flaps are a total however the links are aggregated.
        ("Link Flaps (total)", flaps, "none", 0, sides(RED, "#ef9a9a"), {"soft_max": 10, "min": 0}),
    ]

    w, head, h, row_gap = 6, 3, 7, 1
    out = [{"id": next_id(), "type": "row", "title": "Cumulative Trends", "collapsed": False, "gridPos": {"x": 0, "y": y, "w": 24, "h": 1}, "panels": []}]
    for i, (title, targets, unit, decimals, overrides, axis) in enumerate(cards):
        x, top = (i % 4) * w, y + 1 + (i // 4) * (head + h + row_gap)
        overrides = capitalized(overrides)
        # Grafana packs panels upward, so leaving the rows empty closes the gap
        # again; an empty transparent panel is what holds it open.
        if i and not i % 4:
            out.append(text_panel("", 0, top - row_gap, 24, row_gap))
        out.append(trend_header(title, x, top, w, head, targets, unit, decimals, overrides, titled=True))
        out.append(timeseries("", x, top + head, w, h, targets, unit, overrides, legend=False, **axis))
    return out


def switch_dashboard():
    crumb = ("## [Datacenter](/d/" + UID_HOME + "?var-metric=${metric}&var-side=${side}) / ${switch}")
    panels = [
        text_panel(crumb, 0, 0, 24, 2),
        # Hidden for now; uncomment to restore the operation-state badge.
        # mode_stat(23, 0, 1, 2),
        port_grid("local", 2),
        port_grid("remote", 12),
    ] + trends(22)
    variables = [
        SWITCH_VAR,
        # Rating Score by default here (Home's own METRIC_VAR keeps Select Metric).
        dict(METRIC_VAR, current={"text": "Rating Score", "value": "rating_score"}),
        SIDE_VAR,
        custom_var("agg", "Aggregation", [(name, str(i)) for i, name in enumerate(AGGREGATIONS)]),
        custom_var("trend_target", "Side", [("Local", "local"), ("Remote", "remote")]),
    ]
    # Unnumbered: lives in Example Dashboards, out of the main folder's numbered list.
    return dashboard(UID_SWITCH, "Switch View", panels, variables, time_from="now-6h")


PAGES = [(OUT_MISC, "datacenter.json", switch_dashboard)]


if __name__ == "__main__":
    write(PAGES)
