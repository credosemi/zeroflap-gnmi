#!/usr/bin/env python3
"""Port (Media) and Port (Host): one port's cable diagram, Status card and
trend cards.

The cable diagram names each end's transceiver from CABLES; a part number not
listed there shows as the bare part number."""

from common import (
    CARD, CELL_EMPTY, DPORTS, GOOD_WHITE, GRAY, GREEN, LINE, ORANGE, OUT_MISC, RED, SIDES, TARGETS,
    TEXT, TEXT_DIM, UID_HOME, UID_PORT, UID_SWITCH, YELLOW, color, custom_var, dashboard, link, override,
    panel, port_url, query_var, target, text_panel, write,
)
from canvas import Canvas, canvas_panel
from charts import timeseries, trend_header
from flags import FLAG_CHIPS, RATING_CHIPS

# Part number -> (local end's transceiver, remote end's transceiver), as the
# cable diagram labels them. Add a line here for a new cable and regenerate.
CABLES = {
    "CFZ4D4S1M12EA1OR": ("400G QSFP-DD DR4", "200G QSFP DR2"),
    "CFZ8D8S2M12AA1HW": ("800G OSFP 2xDR4 IHS", "800G OSFP 2xDR4 RHS"),
    "CFZ8D8S2M12AB1HW": ("800G OSFP 2xDR4 IHS", "800G OSFP 2xDR4 RHS"),
    "CFZ8D8S2M12BA1HW": ("800G OSFP 2xDR4 RHS", "800G OSFP 2xDR4 IHS"),
    "CFZ8D8S4M12AA1HW": ("1.6T OSFP 2xDR4 IHS", "1.6T OSFP 2xDR4 RHS"),
    "CAC8D8S2M12AA1EA": ("800G OSFP AEC", "800G OSFP AEC"),
    "CAC8D8S4M12AA1EA": ("1.6T OSFP AEC", "1.6T OSFP AEC"),
}


def cable_diagram(names):
    """Local and remote module with a 2x2 cell per side (rows dport, columns host/media)."""
    c = Canvas(1600, 230)
    modules = {"local": 100, "remote": 1030}
    mw, top, mh = 470, 25, 180
    cw, ch = 222, 75

    def cell_x(tgt, side):
        # The remote module is mirrored, so media faces the cable at both ends
        # and host faces its own switch: the local pair reads host-then-media
        # and the remote pair media-then-host.
        order = SIDES if tgt == "local" else SIDES[::-1]
        return modules[tgt] + 10 + order.index(side) * (cw + 6)

    def cell_y(d):
        return top + 17 + d * (ch + 6)

    bars, boxes = {}, {}
    for tgt, bar_x in (("local", 20), ("remote", 1540)):
        bars[tgt] = c.rect(bar_x, top, 40, mh, bg=CARD, border="#5a5a5a", border_width=1, radius=4)
        # Canvas text takes a size and a color, but no weight: white stands in
        # for the bold the element config has no option for.
        c.rect(bar_x + 20 - 90, top + mh / 2 - 16, 180, 32, text=tgt.upper(), size=18, color=TEXT, rotation=-90 if tgt == "local" else 90)
    for tgt, mx in modules.items():
        boxes[tgt] = c.rect(mx, top, mw, mh, bg=CARD, border="#6a6a6a", border_width=2, radius=8)
    # One line per dport at its cell row: switch stubs in orange, and the cable
    # itself colored by its worst band (white when good).
    for d in DPORTS:
        y = (top + mh / 2 - (cell_y(d) + ch / 2)) / (mh / 2)
        c.connect(bars["local"], y, boxes["local"], y, color=ORANGE, width=3)
        c.connect(boxes["remote"], y, bars["remote"], y, color=ORANGE, width=3)
        c.connect(boxes["local"], y, boxes["remote"], y, color=LINE, color_field=f"line {d}", width=3)

    for tgt, mx in modules.items():
        c.rect(mx + mw / 2 - 110, top - 11, 220, 22, field=f"pn_{tgt}", text="-", size=12, bg="#2b2b2b", border="#6a6a6a", border_width=1, radius=11)
        c.rect(mx + mw - 70, top - 10, 60, 20, field=f"temp {tgt}", text="-", size=11, bg="#2b2b2b", border="#6a6a6a", border_width=1, radius=10)
        for d in DPORTS:
            for side in SIDES:
                x, y, key = cell_x(tgt, side), cell_y(d), f"{tgt} {d} {side}"
                go = [link(f"{tgt} dport {d} {side}", port_url("${port}", d, tgt, side))]
                c.rect(x, y, cw, ch, bg="#262626", border="#3a3a3a", border_field=f"sel {key}", border_width=2, radius=6, links=go)
                for i, label in enumerate(("Rating Score:", "SNR:", "Pre-FEC BER:")):
                    c.rect(x + 10, y + 6 + i * 22, 100, 20, text=label, size=12, color="#cfcfcf", align="left", links=go)
                c.rect(x + cw - 44, y + 8, 34, 16, field=f"rating {key}", text="-", size=10, color="#000000",
                       bg=CELL_EMPTY, bg_field=f"brating {key}", radius=8, links=go)
                c.rect(x + cw - 100, y + 28, 90, 20, field=f"snr {key}", text="-", size=12, align="right", links=go)
                c.rect(x + cw - 136, y + 50, 90, 20, field=f"ber {key}", text="-", size=12, align="right", links=go)
                c.rect(x + cw - 44, y + 50, 34, 20, field=f"bin {key}", text="", size=12, align="right", links=go)

    p = 'source=~"$switch", port="$port"'
    cell = "{{target}} {{id}} {{side}}"
    targets = [
        target("R", f"credo:dc:rating_score{{{p}}}", f"rating {cell}"),
        target("RB", f"credo:dc_band:rating_score{{{p}}}", f"brating {cell}"),
        target("S", f"credo:dc:snr{{{p}}}", f"snr {cell}"),
        target("BER", f"credo:dc:pre_fec_ber{{{p}}}", f"ber {cell}"),
        target("BIN", f"credo:dc:fec_bin_max{{{p}}}", f"bin {cell}"),
        target("T", f"max by (target) (credo:dc:temperature{{{p}}})", "temp {{target}}"),
        target("LN", f'max by (id) ({{__name__=~"credo:dc_band:(rating_score|link_status)", {p}}})', "line {{id}}"),
        target("SEL", "vector(1)", "sel ${target} ${dport} ${side}"),
    ]
    pn_overrides = []
    for tgt in TARGETS:
        expr = (f'max by (pn_{tgt}) (label_replace(credo_firmware_status_flags{{source=~"$switch", interface="$interface", target="{tgt}"}}, '
                f'"pn_{tgt}", "$1", "part_number", "(.*)"))')
        targets.append(target(f"PN_{tgt}", expr, fmt="table"))
        idx = TARGETS.index(tgt)
        mapping = {pn: {"text": pair[idx], "index": i} for i, (pn, pair) in enumerate(sorted(names.items()))}
        pn_overrides.append(override("byName", f"pn_{tgt}", mappings=[{"type": "value", "options": mapping}] if mapping else []))
    bins = {str(b): {"text": f"({b})", "index": b} for b in range(17)}
    overrides = pn_overrides + [
        override("byRegexp", "^rating .*", decimals=0),
        override("byRegexp", "^snr .*", decimals=1),
        override("byRegexp", "^ber .*", unit="sci", decimals=2),
        override("byRegexp", "^bin .*", mappings=[{"type": "value", "options": bins}]),
        override("byRegexp", "^temp .*", unit="celsius", decimals=1),
        override("byRegexp", "^line .*", thresholds={"mode": "absolute", "steps": [{"color": GOOD_WHITE, "value": None}, {"color": YELLOW, "value": 1}, {"color": RED, "value": 2}]}),
        override("byRegexp", "^sel .*", color={"mode": "fixed", "fixedColor": "#ffffff"}),
    ]
    return canvas_panel("", 0, 2, 24, 8, c, targets, overrides=overrides, transparent=True)


def flag_chip_code(register, sel, high, low):
    """One number for a condition chip, which its value mappings turn into a
    label and color: 0 off, 1/2 high warning/alarm, 3/4 low warning/alarm, 5/6
    both (one chip reading "Hi/Lo" in the worse color). Read off the raw register byte, so it works
    whether or not zf-gnmi also sends the bits as leaves."""
    byte = f"max(credo_telemetry_{register}{{{sel}}})"

    def bit(n):
        return f"(floor({byte} / {2 ** n}) % 2)"

    def severity(alarm, warning):
        return f"clamp_max(2 * {bit(alarm)} + {bit(warning)}, 2)"

    hi, lo = severity(*high), severity(*low)
    on_hi, on_lo = f"({hi} > bool 0)", f"({lo} > bool 0)"
    worse = f"({lo} + clamp_min({hi} - {lo}, 0))"
    return (f"{on_hi} * (1 - {on_lo}) * {hi} + {on_lo} * (1 - {on_hi}) * (2 + {lo}) "
            f"+ {on_hi} * {on_lo} * (4 + {worse})")


def status_panel(x, y, L, side, height=9):
    """The Status card: link status, uptime, flaps, flag chips, serial, part
    number, telemetry version and firmware."""
    # A design space of the panel's own shape (6 columns are about 410 px wide; a
    # panel is 38 px per row less one gap), so the chips keep their proportions
    # in a taller card instead of stretching; the rows share out the height.
    c = Canvas(400, round(400 * (38 * height - 8) / 410))
    flags = 96
    each = (c.h - 4 - flags) / 7
    rows = [("Link Status", each), ("Link Uptime", each), ("Link Flaps", each), ("Flags", flags), ("Serial Number", each),
            ("Part Number", each), ("Telemetry Version", each), ("Firmware Version", each)]
    yy = 2
    for i, (label, row) in enumerate(rows):
        c.rect(12, yy, 150, row, text=label, size=14, color="#dddddd", align="left")
        if i:
            c.connect(c.rect(0, yy - 5, 10, 10), 0, c.rect(390, yy - 5, 10, 10), 0, width=1)
        if label == "Link Status":
            c.rect(276, yy + (row - 22) / 2, 112, 22, field="status", text="-", size=12, color=GRAY, color_field="status", border="#3a3a3a", border_width=1, radius=11)
        elif label == "Flags":
            chips = [chip for _, chip, optical in RATING_CHIPS if optical <= (side == "media")]
            chips += [chip for chip, _, _, _, optical in FLAG_CHIPS if optical <= (side == "media")]
            # A chip off reads its plain name in gray; on, its mapping's label and color.
            for j, chip in enumerate(chips):
                cx, cy = 70 + (j % 4) * 82, yy + 6 + (j // 4) * 30
                c.rect(cx, cy, 78, 26, field=f"chip {chip}", text=chip, size=11, color=GRAY, color_field=f"chip {chip}",
                       border="#555555", border_field=f"chip {chip}", border_width=1, radius=13)
        else:
            field = {"Link Uptime": "uptime", "Link Flaps": "flaps", "Serial Number": "sn", "Part Number": "pn",
                     "Telemetry Version": "tv", "Firmware Version": "fw"}[label]
            c.rect(180, yy, 208, row, field=field, text="-", size=14, align="right")
        yy += row

    targets = [
        target("ST", f"min(credo_telemetry_link_status{{{L}}})", "status"),
        target("UP", f"max(credo_telemetry_link_up_time{{{L}}})", "uptime"),
        target("FL", f"max(credo_telemetry_link_down_counter{{{L}}})", "flaps"),
        target("SN", f'max by (sn) (label_replace(credo_telemetry_link_status{{{L}}}, "sn", "$1", "serial_number", " *(.*?) *"))', fmt="table"),
        # The part number rides on the firmware reading, as for the cable diagram.
        target("PN", (f'max by (pn) (label_replace(credo_firmware_status_flags{{source=~"$switch", interface="$interface", target="$target"}}, '
                      f'"pn", "$1", "part_number", " *(.*?) *"))'), fmt="table"),
        target("TV", f"max(credo_telemetry_telemetry_version{{{L}}})", "tv"),
        target("FW", (f'max by (fw) (label_replace(credo_firmware_status_flags{{source=~"$switch", interface="$interface", target="$target", operational="a"}}, "fw", "$1", "image_a", "(.*)")'
                      f' or label_replace(credo_firmware_status_flags{{source=~"$switch", interface="$interface", target="$target", operational="b"}}, "fw", "$1", "image_b", "(.*)"))'), fmt="table"),
    ]
    overrides = [
        override("byName", "status", mappings=[{"type": "value", "options": {"1": {"text": "Connected", "color": GREEN, "index": 0}, "0": {"text": "Down", "color": RED, "index": 1}}}]),
        override("byName", "uptime", unit="dtdhms"),
        override("byName", "flaps", decimals=0),
        # The Credo telemetry spec major version the link is read with.
        override("byName", "tv", mappings=[{"type": "value", "options": {
            "1": {"text": "1.x", "index": 0}, "2": {"text": "2.x", "index": 1}}}]),    ]
    quiet = "#6f6f6f"
    for i, (category, chip, optical) in enumerate(RATING_CHIPS):
        if optical > (side == "media"):
            continue
        # The category in the link's newest sample: an older series, under the
        # list the link had before, lingers a few minutes after it changes.
        newest = f"scalar(max(timestamp(credo_telemetry_rating_score{{{L}}})))"
        listed = f'credo_telemetry_rating_score{{{L}, lowest_rating_category=~"(.*,)?{category}(,.*)?"}}'
        targets.append(target(f"R{i}", f"count(timestamp({listed}) == {newest})", f"chip {chip}"))
        on = RED if category == "LINK_DOWN_COUNTER" else YELLOW
        overrides.append(override("byName", f"chip {chip}", mappings=[{"type": "value", "options": {"1": {"text": chip, "color": on, "index": 0}}}]))
    for i, (chip, register, high, low, optical) in enumerate(FLAG_CHIPS):
        if optical > (side == "media"):
            continue
        # From credo:port:flag_chip (prometheus/rules.yml), not inlined: the
        # inline form repeated its register selector about thirteen times per
        # chip and pushed this panel's query payload to 23 KB, over the
        # request-body limit some proxies and firewalls put in front of Grafana
        # (8 KB on AWS WAF), which then reject the query.
        targets.append(target(f"F{i}", f'max(credo:port:flag_chip{{{L}, chip="{chip}"}})', f"chip {chip}"))
        labels = [chip, f"{chip} High", f"{chip} High", f"{chip} Low", f"{chip} Low", f"{chip} Hi/Lo", f"{chip} Hi/Lo"]
        colors = [quiet, YELLOW, RED, YELLOW, RED, YELLOW, RED]
        overrides.append(override("byName", f"chip {chip}", mappings=[{"type": "value", "options": {
            str(code): {"text": text, "color": col, "index": code} for code, (text, col) in enumerate(zip(labels, colors))}}]))
    return canvas_panel("Status", x, y, 6, height, c, targets, overrides=overrides)


def port_dashboard(names, side):
    L = 'source=~"$switch", interface="$interface", id="$dport", side="$side", target="$target"'
    # Temperature is the module's, one reading whichever dport or side.
    T = 'source=~"$switch", interface="$interface", target="$target"'

    def now(metric, sel=L, agg="max"):
        return f"{agg}(credo_telemetry_{metric}{{{sel}}})"

    def lowest(metric, sel=L):
        return f"min(min_over_time(credo_telemetry_{metric}{{{sel}}}[$__range]))"

    def highest(metric, sel=L):
        return f"max(max_over_time(credo_telemetry_{metric}{{{sel}}}[$__range]))"

    def line(ref, expr, legend):
        return target(ref, expr, legend, instant=False)

    def eye(level):
        return f'min(credo_telemetry_eye_height{{{L}, level="{level}"}})'

    hide_line = {"viz": True, "legend": False, "tooltip": False}
    eyes = {"TOP": ("2", "#00f2ff"), "MID": ("1", "#6a4ac4"), "BOT": ("0", "#4caf50")}

    # Each card: its header (label, query), the labels it shows in their line's
    # color (the rest dimmed), its lines, extra overrides, and the y range.
    # Status and the FEC histogram take a whole card each.
    cards = {
        "Rating Score": (
            [("CURRENT", now("rating_score", agg="min")), ("MIN", lowest("rating_score")), ("MAX", highest("rating_score"))],
            [line("A", now("rating_score", agg="min"), "CURRENT")],
            {"CURRENT": "#7e57c2"}, "none", 0, [], {"soft_max": 100, "min": 0, "fill": 25}),
        "Optical Rx Power (dBm)": (
            [("CURRENT MIN", now("optical_rx_power_min")), ("CURRENT MAX", now("optical_rx_power_max")),
             ("MIN", lowest("optical_rx_power_min")), ("MAX", highest("optical_rx_power_max"))],
            [line("A", now("optical_rx_power_min"), "CURRENT MIN"), line("B", now("optical_rx_power_max"), "CURRENT MAX")],
            {"CURRENT MIN": "#ff7043", "CURRENT MAX": "#29b6f6"}, "dBm", 2, [], {"soft_min": 0, "soft_max": 3}),
        "MPI Index": (
            [("CURRENT", now("mpi")), ("MINIMUM", lowest("mpi")), ("MAXIMUM", highest("mpi"))],
            [line("A", now("mpi"), "CURRENT")],
            {"CURRENT": "#1e88e5"}, "none", 2, [], {"soft_min": 0, "soft_max": 2, "fill": 25}),
        "SNR (dB)": (
            [("CURRENT", now("snr", agg="min")), ("MIN", lowest("snr")), ("LTP", now("ltp", agg="min"))],
            [line("A", now("snr", agg="min"), "CURRENT"), line("B", now("ltp", agg="min"), "LTP")],
            {"CURRENT": "#ab47bc", "LTP": "#26c6da"}, "dB", 1,
            # LTP is a line of its own (unfilled) and sits in the 50s; a soft top
            # of 60 ends the axis on a label rather than just above the last one.
            [override("byName", "LTP", custom__fillOpacity=0)], {"soft_min": 0, "soft_max": 60, "fill": 25}),
        "BER": (
            [("PRE-FEC BER", now("pre_fec_ber")), ("UC ERRORS", now("post_fec_errors"))],
            [line("A", now("pre_fec_ber"), "PRE-FEC BER"),
             line("B", f"max(credo:pre_fec_ber_recent:10m{{{L}}})", "RECENT (10M)"),
             line("C", now("post_fec_errors"), "UC ERRORS")],
            {"PRE-FEC BER": "#4ac4aa", "RECENT (10M)": "#ffd54f"}, "sci", 2,
            [override("byName", "UC ERRORS", unit="none", decimals=0, custom__hideFrom=hide_line)],
            {"log": True, "soft_min": 1e-12, "soft_max": 1e-5}),
        "Temperature (°C)": (
            [("CURRENT", now("temperature", T)), ("MIN", lowest("temperature", T)), ("MAX", highest("temperature", T))],
            [line("A", now("temperature", T), "CURRENT")],
            {"CURRENT": ORANGE}, "celsius", 1, [], {"soft_min": 20, "soft_max": 65, "fill": 25}),
        "Eye Height (mV)": (
            [(name, eye(level)) for name, (level, _) in eyes.items()],
            [line(name[0], eye(level), name) for name, (level, _) in eyes.items()],
            {name: c for name, (_, c) in eyes.items()}, "none", 0, [], {"min": 0, "max": 100, "fill": 25}),
    }
    # Card order for the side, with the histogram right after the BER chart it
    # belongs to. The host side has
    # no optics, so no Optical Rx Power or MPI.
    layout = {
        "media": [
            ("Rating Score", 0, 0), ("Optical Rx Power (dBm)", 1, 0), ("Status", 2, 0), ("MPI Index", 3, 0),
            ("SNR (dB)", 0, 1), ("BER", 1, 1), ("FEC Histogram", 2, 1), ("Temperature (°C)", 3, 1),
            ("Eye Height (mV)", 0, 2),
        ],
        "host": [
            ("Rating Score", 0, 0), ("SNR (dB)", 1, 0), ("Temperature (°C)", 2, 0), ("Status", 3, 0),
            ("BER", 0, 1), ("FEC Histogram", 1, 1), ("Eye Height (mV)", 2, 1),
        ],
    }[side]

    crumb = ("## [Datacenter](/d/" + UID_HOME + "?var-side=${side}) / "
             "[${switch}](/d/" + UID_SWITCH + "?var-switch=${switch}&var-side=${side}) / Port ${port}")
    panels = [text_panel(crumb, 0, 0, 24, 2), cable_diagram(names)]
    # Cards on a grid of (column, row). Charts are this tall because Grafana
    # spaces axis labels by height, and shorter ones label SNR only at 0/20/40
    # and a log axis only every other decade.
    w, head, h, row_gap = 6, 3, 11, 1
    for title, col, row in layout:
        x, y = col * w, 10 + row * (head + h + row_gap)
        if title == "Status":
            panels.append(status_panel(x, y, L, side, head + h))
            continue
        if title == "FEC Histogram":
            # Its own card, beside the BER chart.
            panels.extend(fec_histogram(x, y, w, head, h))
            continue
        items, lines, colors, unit, decimals, extra, axis = cards[title]
        axis = dict(axis)
        fill = axis.pop("fill", 0)
        heads = [color(label, colors.get(label, TEXT_DIM)) for label, _ in items]
        # UC errors are a count beside a BER.
        heads += [override("byName", label, unit="none", decimals=0) for label, _ in items if label == "UC ERRORS"]
        header = [target(f"H{i}", q, label) for i, (label, q) in enumerate(items)]
        if title == "Eye Height (mV)":
            # Each eye on a 0-100 chart of its own, stacked under the card's
            # title and values. The title goes on the header so the
            # three charts come out the same height, and so label alike. Its own
            # header height, not the generic cards' (that one needs more room
            # now it carries a title too; this one needs much less).
            eye_head = 3
            each = (head + h - eye_head) // 3
            panels.append(trend_header(title, x, y, w, eye_head, header, unit, decimals, heads, titled=True))
            for i, (ln, (name, c)) in enumerate(zip(lines, colors.items())):
                panels.append(timeseries("", x, y + eye_head + i * each, w, each, [ln], unit, [color(name, c)],
                                         fill=fill, legend=False, **axis))
            continue
        # Four values to a card leaves each a quarter of the width.
        panels.append(trend_header(title, x, y, w, head, header, unit, decimals, heads, value_size=18 if len(items) > 3 else 22, titled=True))
        panels.append(timeseries("", x, y + head, w, h, lines, unit, [color(n, c) for n, c in colors.items()] + extra,
                                 fill=fill, legend=False, **axis))

    # Grafana packs panels upward, so leaving the rows empty closes the gap
    # again; an empty transparent panel is what holds it open.
    for r in sorted({row for _, _, row in layout})[1:]:
        panels.append(text_panel("", 0, 10 + r * (head + h + row_gap) - row_gap, 24, row_gap))

    variables = [
        query_var("switch", "Switch", "label_values(credo:dc:rating_score, source)"),
        query_var("port", "Port", 'label_values(credo:dc:rating_score{source=~"$switch"}, port)', sort=3),
        query_var("interface", "Interface name", 'label_values(credo:dc:rating_score{source=~"$switch", port="$port"}, interface)', hide=2),
        custom_var("target", "Side", [("Local", "local"), ("Remote", "remote")]),
        query_var("dport", "DPort", 'label_values(credo:dc:rating_score{source=~"$switch", port="$port"}, id)', sort=3),
        # Fixed per dashboard: the other side is the other dashboard, reached by
        # its cell in the cable diagram.
        {"name": "side", "type": "constant", "hide": 2, "query": side,
         "current": {"text": side, "value": side}, "options": [{"text": side, "value": side, "selected": True}]},
    ]
    # Unnumbered: lives in the . folder, out of the main folder's numbered list.
    return dashboard(f"{UID_PORT}-{side}", f"Port View ({side.title()})", panels, variables, time_from="now-6h")


def fec_histogram(x, y, w, head, h):
    """The FEC histogram for this dport and side: each bin's codewords since
    its counters were cleared (Cumulative) and since the sample before
    (Instantaneous).

    Two blocks, as the other cards are, but the head carries the title alone:
    the bars are named by a legend in their colors rather than by totals above
    them.
    """
    sel = 'source=~"$switch", interface="$interface", id="$dport", side="$side", target="$target"'
    by_bin = f'max by (bin) (credo_telemetry_fec_histogram{{{sel}}})'
    # idelta: the difference of the last two samples. Telegraf
    # exports zf-gnmi's collection time, so Prometheus keeps one sample per
    # poll and those are two polls, not one sample scraped twice.
    # The range only has to be wide enough to hold two polls -- idelta reads the
    # last two whatever their spacing, so this does not smooth a fast switch --
    # and an EOS switch takes over two minutes a link, which a 2m one missed.
    delta_by_bin = f'clamp_min(max by (bin) (idelta(credo_telemetry_fec_histogram{{{sel}}}[10m])), 0)'
    cum_color, inst_color = "#4ac4aa", "#6a4ac4"
    cumulative = f'label_replace({by_bin}, "kind", "Cumulative", "", "")'
    instant = f'label_replace({delta_by_bin}, "kind", "Instantaneous", "", "")'
    # The head carries the legend, where the other cards carry their values.
    # Drawn here rather than by the chart below, whose own legend Grafana only
    # places under or beside it, never above. A text panel, not the stat one
    # the other heads are: with no value to show that reads "No data".
    swatches = "".join(
        f'<span style="display:inline-flex;align-items:center;gap:6px;margin:0 10px;">'
        f'<span style="width:14px;height:4px;border-radius:2px;background:{c};"></span>'
        f'<span style="font-size:12px;color:{TEXT_DIM};">{name}</span></span>'
        for name, c in (("Cumulative", cum_color), ("Instantaneous", inst_color)))
    header = panel(
        "text", "FEC Histogram", x, y, w, head,
        options={"mode": "html",
                 "content": f'<div style="height:100%;display:flex;align-items:center;justify-content:center;">{swatches}</div>'})
    chart = panel(
        "barchart", "", x, y + head, w, h, [target("A", f"{cumulative} or {instant}", fmt="table")],
        transformations=[
            {"id": "groupingToMatrix", "options": {"columnField": "kind", "rowField": "bin", "valueField": "Value"}},
            {"id": "convertFieldType", "options": {"conversions": [{"targetField": "bin\\kind", "destinationType": "number"}], "fields": {}}},
            {"id": "sortBy", "options": {"fields": {}, "sort": [{"field": "bin\\kind"}]}},
            {"id": "convertFieldType", "options": {"conversions": [{"targetField": "bin\\kind", "destinationType": "string"}], "fields": {}}},
            {"id": "organize", "options": {"renameByName": {"bin\\kind": "bin"}, "indexByName": {"bin\\kind": 0, "Cumulative": 1, "Instantaneous": 2}}},
        ],
        # Log, floored at 0.1 so a bin of 1 still shows a bar, and labelled by
        # decade (1e+11). The unit sits on the two
        # counts only: a panel-wide one also formats the bin numbers on their way
        # to text ("0e+0"), and fixed decimals label every minor tick of the axis.
        fieldConfig={"defaults": {"min": 0.1, "color": {"mode": "palette-classic"}, "custom": {"fillOpacity": 80, "lineWidth": 1, "scaleDistribution": {"type": "log", "log": 10}}, "mappings": []},
                     "overrides": [override("byName", "Cumulative", color={"mode": "fixed", "fixedColor": cum_color}, custom__fillOpacity=50, unit="sci"),
                                   override("byName", "Instantaneous", color={"mode": "fixed", "fixedColor": inst_color}, unit="sci")]},
        options={"xField": "bin", "orientation": "vertical", "showValue": "never", "barWidth": 0.9, "groupWidth": 0.8, "xTickLabelRotation": 0,
                 "legend": {"displayMode": "list", "placement": "bottom", "showLegend": False}, "tooltip": {"mode": "multi", "sort": "none"}},
    )
    return [header, chart]


PAGES = [(OUT_MISC, f"port-{side}.json", lambda side=side: port_dashboard(CABLES, side)) for side in ("media", "host")]


if __name__ == "__main__":
    write(PAGES)
