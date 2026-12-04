#!/usr/bin/env python3
"""Telemetry: a histogram per field of every link's newest sample."""

import math
import re

from common import (
    LINK, OUT_CREDO, TEXT, UID_TELEMETRY, color, custom_var, dashboard, override, panel, query_var, target,
    text_panel, write,
)
from flags import any_bit

# How every link is doing, as a histogram per field: each link's newest sample
# in the window, binned.
TELEMETRY_SEL = 'source=~"$switch", target=~"$target", side=~"$side"'
# The links in view: a sample in the window, under a picked operational state.
TELEMETRY_LINKS = (f'count by ({LINK}) (last_over_time(credo_telemetry_link_status{{{TELEMETRY_SEL}, '
                   f'operation_mode=~"$opstate"}}[$__range]))')


def latest(field, extra=""):
    """A link's newest value of a field in the window."""
    return (f"(max by ({LINK}) (last_over_time(credo_telemetry_{field}{{{TELEMETRY_SEL}{extra}}}[$__range]))"
            f" and on({LINK}) {TELEMETRY_LINKS})")


def threshold_bins(value, edges, labels):
    """labels[0] below edges[0], labels[i] in [edges[i-1],
    edges[i]), the last at or above the last edge."""
    bins = [(labels[0], f"{value} < {edges[0]}")]
    bins += [(labels[i + 1], f"{value} >= {lo} < {hi}") for i, (lo, hi) in enumerate(zip(edges, edges[1:]))]
    return bins + [(labels[-1], f"{value} >= {edges[-1]}")]


def flag_bins(field, alarm, warning):
    """Alarm if any alarm bit is set, else warning if any warning bit is, else
    clean. Bits are numbered from the least significant."""
    byte = latest(field)
    a, w = any_bit(byte, alarm), any_bit(byte, warning)
    return [("clean", f"{a} + {w} == 0"), ("warning", f"({a} == 0) and on({LINK}) ({w} > 0)"), ("alarm", f"{a} > 0")]


# Bar colors, interpolated between fixed stops. _jsround rounds halves up, as
# JavaScript's Math.round does, rather than to even as Python's round() does.
def _jsround(v):
    return int(v + 0.5) if v >= 0 else -int(-v + 0.5)


def _lerp(a, b, t):
    ca = [int(a[i:i + 2], 16) for i in (1, 3, 5)]
    cb = [int(b[i:i + 2], 16) for i in (1, 3, 5)]
    return "rgb(" + ",".join(str(_jsround(x + (y - x) * t)) for x, y in zip(ca, cb)) + ")"


def _sample(stops, t):
    seg = t * (len(stops) - 1)
    lo = int(seg)
    return _lerp(stops[lo], stops[min(lo + 1, len(stops) - 1)], seg - lo)


def gradient_colors(n):
    stops = ["#1565c0", "#00838f", "#2e7d32", "#f9a825", "#c62828"]
    return [_sample(stops, 0 if n == 1 else i / (n - 1)) for i in range(n)]


def zone_colors(n):
    stops, mid = ["#1565c0", "#2e7d32", "#f9a825", "#c62828"], (n - 1) / 2
    return [_sample(stops, 0 if mid == 0 else abs(i - mid) / mid) for i in range(n)]


def _first_int(label):
    m = re.search(r"-?\d+", label)
    return int(m.group()) if m else 0


def temperature_colors(labels):
    out = []
    for t in map(_first_int, labels):
        if t >= 80:
            out.append("#d60202")
        elif t >= 50:
            out.append(_lerp("#fdd835", "#ef4c00", (t - 50) / 20))
        else:
            out.append(_lerp("#81c784", "#2e7d32", min(max(t, 0) / 50, 1)))
    return out


def eye_colors(labels):
    mv = [_first_int(l) for l in labels]
    green = [i for i, v in enumerate(mv) if v > 30]
    g_min, g_max = (min(green), max(green)) if green else (0, 0)
    return [_lerp("#66bb6a", "#1b5e20", 1 if g_max == g_min else (i - g_min) / (g_max - g_min)) if v > 30
            else "#f9a825" if v >= 15 else "#c62828" for i, v in enumerate(mv)]


BAR_RED, BAR_NEUTRAL = "rgb(220,50,50)", "#9e9e9e"


def fec_colors(labels):
    base = gradient_colors(len(labels))
    return [BAR_RED if l == "U" or (l.isdigit() and int(l) >= 13) else base[i] for i, l in enumerate(labels)]


def ber_colors(labels):
    base = gradient_colors(len(labels))
    exps = [re.search(r"e\s*(-?\d+)", l, re.I) for l in labels]
    return [BAR_RED if l != "0" and m and int(m.group(1)) >= -6 else base[i] for i, (l, m) in enumerate(zip(labels, exps))]


def rx_power_colors(labels):
    base = zone_colors(len(labels))
    out = []
    for i, l in enumerate(labels):
        nums = [float(n) for n in re.findall(r"-?\d+(?:\.\d+)?", l)]
        lo, hi = ((-math.inf, nums[0]) if "<" in l else (nums[0], math.inf) if ">" in l else (nums[0], nums[1]))
        out.append(BAR_RED if lo < -8.4 or hi > 6.5 else base[i])  # Rx power low/high alarm limits
    return out


def dist_bars(title, x, y, bins, colors):
    """A histogram card: one bar per bin, each its own color, every bin shown
    (an empty one at 0) in bin order."""
    parts = [f'label_replace(label_replace(count({cond}) or vector(0), "bin", "{label}", "", ""), "i", "{i:02d}", "", "")'
             for i, (label, cond) in enumerate(bins)]
    # Eye height's 21 bins are too many to label each, so every other one is
    # labelled, from the left (0-4, 10-14, ... >= 100). Grafana skips labels to
    # keep them this many px apart, which at a card's width is every other bar.
    spacing = 20 if len(bins) > 20 else 0
    return panel(
        "barchart", title, x, y, 6, 9, [target("A", " or ".join(parts), fmt="table")],
        transformations=[
            {"id": "organize", "options": {"excludeByName": {"Time": True}, "renameByName": {"Value": "links"}}},
            {"id": "convertFieldType", "options": {"conversions": [{"targetField": "i", "destinationType": "number"}], "fields": {}}},
            {"id": "sortBy", "options": {"fields": {}, "sort": [{"field": "i"}]}},
        ],
        # Each bar takes its color from the bin's index, which is a field of its
        # own (hidden), mapped to that bin's color.
        fieldConfig={"defaults": {"min": 0, "color": {"mode": "fixed", "fixedColor": BAR_NEUTRAL},
                                  "custom": {"fillOpacity": 100, "lineWidth": 0}, "mappings": []},
                     "overrides": [override("byName", "i", custom__hideFrom={"viz": True, "legend": True, "tooltip": True},
                                            mappings=[{"type": "value", "options": {str(i): {"color": c, "index": i} for i, c in enumerate(colors)}}])]},
        options={"xField": "bin", "colorByField": "i", "orientation": "vertical", "showValue": "never", "barWidth": 0.8,
                 "groupWidth": 0.8, "xTickLabelRotation": -45, "xTickLabelSpacing": spacing,
                 "legend": {"displayMode": "list", "placement": "bottom", "showLegend": False}, "tooltip": {"mode": "single", "sort": "none"}},
    )


def dist_donut(title, x, y, bins, colors):
    """A share card (donut): one query per bin, so the legend keeps the bins'
    order."""
    return panel(
        "piechart", title, x, y, 6, 9,
        [target(chr(65 + i), f"count({cond}) or vector(0)", label) for i, (label, cond) in enumerate(bins)],
        fieldConfig={"defaults": {"color": {"mode": "palette-classic"}, "mappings": []},
                     "overrides": [color(label, c) for (label, _), c in zip(bins, colors)]},
        # Grafana sorts slices largest first unless told not to.
        options={"pieType": "donut", "sort": "none", "displayLabels": [], "legend": {"displayMode": "list", "placement": "right", "showLegend": True, "values": []},
                 "reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False}, "tooltip": {"mode": "single", "sort": "none"}},
    )


def telemetry_dashboard():
    count_sel = 'source=~"$switch", operation_mode=~"$opstate"'

    def links_where(extra=""):
        return f"count by ({LINK}) (last_over_time(credo_telemetry_link_status{{{count_sel}{extra}}}[$__range]))"

    # The four counts, across both sides and interfaces whatever is picked.
    cards = [
        ("Switches", f"count(count by (source) ({links_where()}))"),
        ("Modules", f"count(count by (source, interface) ({links_where()}))"),
        ("Local DPorts", "count(" + links_where(', target="local"') + ")"),
        ("Remote DPorts", "count(" + links_where(', target="remote"') + ")"),
    ]
    panels = [panel("stat", label, i * 3, 0, 3, 3, [target("A", expr)],
                    fieldConfig={"defaults": {"color": {"mode": "fixed", "fixedColor": TEXT}, "unit": "none", "decimals": 0, "mappings": []}, "overrides": []},
                    options={"colorMode": "none", "graphMode": "none", "justifyMode": "center", "textMode": "value",
                             "reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False}})
              for i, (label, expr) in enumerate(cards)]
    # The rest of the counts' row left empty: Grafana would
    # otherwise float the right half of the cards below up into the gap.
    panels.append(text_panel("", 12, 0, 12, 3))

    status, rating = latest("link_status"), latest("rating_score")
    fec, ber = latest("fec_bin_max"), latest("pre_fec_ber")
    ber_bins = [("0", f"{ber} == 0"), ("< 1e-16", f"{ber} > 0 < 1e-16")]
    ber_bins += [(f"1e{e}", f"{ber} >= 1e{e} < 1e{e + 1}") for e in range(-16, -4)]
    ber_bins += [(">= 1e-4", f"{ber} >= 1e-4")]
    snr = threshold_bins(latest("snr"), list(range(10, 31, 2)), ["< 10 dB"] + [f"{a}-{a + 2} dB" for a in range(10, 30, 2)] + [">= 30 dB"])
    ltp = threshold_bins(latest("ltp"), list(range(30, 61, 5)), ["< 30 dB"] + [f"{a}-{a + 5} dB" for a in range(30, 60, 5)] + [">= 60 dB"])
    mpi_edges = [round(0.7 + 0.1 * i, 1) for i in range(9)]
    mpi = threshold_bins(latest("mpi"), mpi_edges, ["< 0.7"] + [f"{a:.1f}-{b:.1f}" for a, b in zip(mpi_edges, mpi_edges[1:])] + [">= 1.5"])
    temp = threshold_bins(latest("temperature"), list(range(30, 81, 5)), ["< 30 °C"] + [f"{a}-{a + 5} °C" for a in range(30, 80, 5)] + [">= 80 °C"])
    rx_labels = ["< -7 dBm"] + [f"{a} to {a + 1} dBm" for a in range(-7, 6)] + [">= 6 dBm"]
    eye_labels = [f"{a}-{a + 4}" for a in range(0, 100, 5)] + [">= 100"]

    def eye(level):
        return threshold_bins(latest("eye_height", f', level="{level}"'), list(range(5, 101, 5)), eye_labels)

    flaps = latest("link_down_counter")
    flap_bins = [("0", f"{flaps} == 0"), ("1", f"{flaps} == 1"), ("2-5", f"{flaps} >= 2 <= 5"),
                 ("6-20", f"{flaps} >= 6 <= 20"), ("21-100", f"{flaps} >= 21 <= 100"), ("> 100", f"{flaps} > 100")]
    uptime = threshold_bins(latest("link_up_time"), [60, 3600, 86400, 604800],
                            ["< 1 min", "1 min - 1 hr", "1 hr - 1 day", "1 day - 1 week", "> 1 week"])
    # Seconds since the link's newest sample: the instant one while it is still
    # reporting, otherwise the last one found in the window.
    stamp = f"timestamp(credo_telemetry_link_status{{{TELEMETRY_SEL}}})"
    age = (f"(time() - max by ({LINK}) ({stamp} or max_over_time({stamp}[$__range:1m])) "
           f"and on({LINK}) {TELEMETRY_LINKS})")
    age_bins = threshold_bins(age, [10, 60, 300, 900, 3600], ["< 10s", "10s - 1 min", "1-5 min", "5-15 min", "15-60 min", "> 1 hour"])
    modes = ["production", "staging", "debug", "down"]
    mode_bins = [(m, f'count by ({LINK}) (last_over_time(credo_telemetry_link_status{{{TELEMETRY_SEL}, operation_mode="{m}", operation_mode=~"$opstate"}}[$__range]))')
                 for m in modes]
    mode_bins.append(("unknown", f'count by ({LINK}) (last_over_time(credo_telemetry_link_status{{{TELEMETRY_SEL}, operation_mode!~"{"|".join(modes)}", operation_mode=~"$opstate"}}[$__range]))'))

    def labels(bins):
        return [b[0] for b in bins]

    fec_bins = [(str(k), f"{fec} == {k}") for k in range(16)] + [("U", f"{fec} == 16")]
    # These call eye_height level 0 Top, while Port View draws level 0 as the
    # bottom eye (BOT).
    charts = [
        ("donut", "Rating Base Distribution", [("Link Down", f"{status} == 0"), ("40", f"{rating} < 60"), ("60", f"{rating} >= 60 < 80"), ("80", f"{rating} >= 80")],
         ["#555555", "#c62828", "#f9a825", "#2e7d32"]),
        ("bars", "FEC Histogram Bin", fec_bins, fec_colors(labels(fec_bins))),
        ("bars", "Pre-FEC BER", ber_bins, ber_colors(labels(ber_bins))),
        ("bars", "SNR Distribution", snr, ["#b71c1c", "#d32f2f", "#f4511e", "#ffb300", "#fdd835", "#81c784", "#66bb6a", "#4caf50", "#43a047", "#388e3c", "#2e7d32", "#1b5e20"]),
        ("bars", "LTP Distribution", ltp, [BAR_NEUTRAL] * len(ltp)),
        ("bars", "MPI Distribution", mpi, gradient_colors(len(mpi))),
        ("bars", "Temperature Distribution", temp, temperature_colors(labels(temp))),
        ("bars", "RX Power (Min)", threshold_bins(latest("optical_rx_power_min"), list(range(-7, 7)), rx_labels), rx_power_colors(rx_labels)),
        ("bars", "RX Power (Max)", threshold_bins(latest("optical_rx_power_max"), list(range(-7, 7)), rx_labels), rx_power_colors(rx_labels)),
        ("bars", "Eye Height (Top)", eye(0), eye_colors(eye_labels)),
        ("bars", "Eye Height (Mid)", eye(1), eye_colors(eye_labels)),
        ("bars", "Eye Height (Bot)", eye(2), eye_colors(eye_labels)),
        ("bars", "Link Flaps", flap_bins, ["#2e7d32", "#FDD56A", "#f9a825", "#ef6c00", "#EF9A9A", "#c62828"]),
        ("bars", "Link Uptime", uptime, [BAR_NEUTRAL] * len(uptime)),
        ("bars", "Module Flags", flag_bins("module_flag", (0, 1, 4, 5), (2, 3, 6, 7)), ["#4caf50", "#f9a825", "#c62828"]),
        ("bars", "Optical Power Flags", flag_bins("optical_power_flag", (0, 1, 4, 5), (2, 3, 6, 7)), ["#4caf50", "#f9a825", "#c62828"]),
        ("bars", "Laser Bias Flags", flag_bins("optical_laser_bias_flag", (0, 1), (2, 3)), ["#4caf50", "#f9a825", "#c62828"]),
        ("donut", "Data Age Distribution", age_bins, ["#2e7d32", "#8bc34a", "#f9a825", "#ef6c00", "#c62828", "#555555"]),
        ("donut", "Operational State Distribution", mode_bins, ["#4caf50", "#42a5f5", "#fb8c00", "#ef5350", "#888888"]),
    ]
    for i, (kind, title, bins, colors) in enumerate(charts):
        x, y = (i % 4) * 6, 3 + (i // 4) * 9
        panels.append((dist_bars if kind == "bars" else dist_donut)(title, x, y, bins, colors))
    models = 'count by (part_number) (last_over_time(credo_firmware_status_flags{source=~"$switch"}[$__range]))'
    panels.append(panel("table", "Transceiver Models", 18, 3 + 4 * 9, 6, 9, [target("A", models, fmt="table")],
                        transformations=[{"id": "organize", "options": {"excludeByName": {"Time": True, "Value": True}}}],
                        fieldConfig={"defaults": {"custom": {"align": "left", "cellOptions": {"type": "auto"}}, "mappings": []}, "overrides": []},
                        options={"showHeader": False, "cellHeight": "md", "footer": {"show": False}}))

    variables = [
        # Side is the link's end, Interface its side (host/media).
        # Both ends is the All option, not an option valued .*: the link
        # bar carries variables to the other pages, where a plain .* would be
        # taken as text and escaped to match nothing.
        custom_var("target", "Side", [("Local", "local"), ("Remote", "remote")], include_all=True),
        dict(custom_var("side", "Interface", [("Media", "media"), ("Host", "host")], include_all=True),
             current={"text": ["Media"], "value": ["media"]}),
        query_var("switch", "Switches", "label_values(credo:dc:rating_score, source)", multi=True, include_all=True, all_value=".*"),
        custom_var("opstate", "Operational State", [(m.title(), m) for m in ("production", "staging", "debug", "provisioning", "down")], include_all=True),
    ]
    # Numbered to list in the main folder in this order (Datacenter, Telemetry,
    # Event Logs, Link Finder, Analytics): Grafana otherwise sorts dashboards
    # alphabetically, with no manual reorder.
    return dashboard(UID_TELEMETRY, "2 - Telemetry", panels, variables, time_from="now-6h")


PAGES = [(OUT_CREDO, "telemetry.json", telemetry_dashboard)]


if __name__ == "__main__":
    write(PAGES)
