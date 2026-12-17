#!/usr/bin/env python3
"""Link Finder: every link (a dport's side of one end) as a row of its newest
telemetry, filtered and sorted."""

from common import (
    BLUE, DROP_PLACEHOLDER, GOOD_WHITE, GRAY, GREEN, LINK, LINKED_TEXT, ORANGE, OUT_CREDO, PORTS, RED, TEXT,
    UID_LINK_FINDER, UID_PORT, YELLOW, custom_var, dashboard, override, panel, query_var, target, textbox_var,
    with_placeholder, write,
)
from pager import page_of, pager, pager_vars

# The scope filters. Time is the dashboard's time range: a link shows if it
# reported in it, with its newest values.
SEL = 'source=~"$switch", target=~"$target", side=~"$side", interface=~"[^0-9]*($port)", id=~"$dport"'
# The Flags filters: one per register. Each option is the comparison that keeps
# a link, applied to the register's credo:lf:flag_level (prometheus/rules.yml):
# 2 * (an alarm bit set) + (a warning bit set). (variable, label, register)
FLAG_GROUPS = [
    ("module", "Module Flags", "module_flag"),
    ("optical", "Optical Power Flags", "optical_power_flag"),
    ("laser", "Laser Bias Flags", "optical_laser_bias_flag"),
]
FLAG_OPTIONS = [("Any", ">= 0"), ("Has Alarm", ">= 2"), ("Has Warning", "% 2 == 1"), ("Has Flags", "> 0"), ("Clean Only", "== 0")]
OP_STATES = [("production", "PRD", GREEN), ("staging", "STG", BLUE), ("debug", "DBG", ORANGE),
             ("provisioning", "PRV", GRAY), ("down", "DWN", RED)]
# Downsample long lookbacks so table refresh stays responsive.
RANGE_STEP = "2m"
FIRMWARE_LOOKBACK = "7d"
FIRMWARE_STEP = "6h"


def newest(metric, sel=SEL, by=LINK):
    """A link's value now or, if it has stopped reporting, its last one in the
    range. Now first: a link's series change labels (operation_mode on a mode
    change), and the range alone would hold both. A bare field name is a
    telemetry field."""
    m = f"{metric if ':' in metric else 'credo_telemetry_' + metric}{{{sel}}}"
    return f"(max by ({by}) ({m}) or on({LINK}) max by ({by}) (last_over_time({m}[$__range:{RANGE_STEP}])))"


# A link in view at zero: the stand-in for a register the link doesn't report
# (the host side has no optical ones).
ZERO = f"(0 * max by ({LINK}) (last_over_time(credo_telemetry_link_status{{{SEL}}}[$__range:{RANGE_STEP}])))"


def firmware(match=""):
    """The model is the firmware series' part number, which belongs to the module
    at that end, so to every dport and side of it (zf-gnmi sends local
    firmware under dport 0 alone). Firmware comes when it's read rather than
    with every sample, so it's looked for over a bounded recent window."""
    sel = 'source=~"$switch"' + (", " + match if match else "")
    return f"last_over_time(credo_firmware_status_flags{{{sel}}}[{FIRMWARE_LOOKBACK}:{FIRMWARE_STEP}])"


def rows(by=LINK):
    """The links that pass the filters, valued by link status. The serial and
    model filters are case-insensitive substring matches."""
    status = newest("link_status", f'{SEL}, serial_number=~"(?i).*${{serial}}.*", operation_mode=~"$opstate"', by)
    out = f"({status} $status)"
    # Leaving out the mismatches, rather than keeping the matches, keeps links
    # whose firmware hasn't been read.
    mismatch = firmware('part_number!~"(?i).*${model}.*"')
    out += f" unless on(source, interface, target) {mismatch}"
    for var, _, name in FLAG_GROUPS:
        level = newest("credo:lf:flag_level", f'{SEL}, register="{name}"')
        out += f" and on({LINK}) (({level} or on({LINK}) {ZERO}) ${var})"
    return out


def lookup(label, values):
    """A number per label value, to sort by: PromQL ranks on values alone."""
    return "(" + " or ".join(f'label_replace(vector({n}), "{label}", "{v}", "", "")' for v, n in values) + ")"


def ordered(expr):
    """expr's series valued by the table's order: port, then target, side and
    dport. Switches tie, so with several a page runs across them by port."""
    out = f'(0 * label_replace({expr}, "port", "$1", "interface", "[^0-9]*([0-9]+).*"))'
    out += f" + on(port) group_left() (8 * {lookup('port', [(p, p) for p in range(1, PORTS + 1)])})"
    out += f" + on(target) group_left() (4 * {lookup('target', [('local', 0), ('remote', 1)])})"
    out += f" + on(side) group_left() (2 * {lookup('side', [('host', 0), ('media', 1)])})"
    return out + f" + on(id) group_left() {lookup('id', [(d, d) for d in range(4)])}"


def info():
    """One series a link on the page, carrying its text columns: switch, port,
    dport, side, interface, serial, op state and model, and the port page's
    url. Valued by its place in the order, which the table sorts on."""
    out = page_of(ordered(rows(f"{LINK}, serial_number, operation_mode")), newest_first=False)
    model = f"0 * topk by (source, interface, target) (1, max by (source, interface, target, part_number) ({firmware()}))"
    out = f"(({out}) + on(source, interface, target) group_left(part_number) {model} or on({LINK}) ({out}))"
    out = f'label_replace({out}, "port", "$1", "interface", "[^0-9]*([0-9]+).*")'
    out = f'label_replace({out}, "serial", "$1", "serial_number", " *([^ ]*) *")'
    out = f'label_join({out}, "link", "|", "source", "port", "id", "side", "target")'
    url = f"/d/{UID_PORT}-$4?var-switch=$1&var-port=$2&var-dport=$3&var-target=$5"
    return f'label_replace({out}, "url", "{url}", "link", "([^|]*)[|]([^|]*)[|]([^|]*)[|]([^|]*)[|]([^|]*)")'


def data_age():
    """Seconds since the link's newest sample."""
    m = f"credo_telemetry_link_status{{{SEL}}}"
    return (f"(time() - max by ({LINK}) (timestamp({m})) or on({LINK}) "
            f"time() - max by ({LINK}) (max_over_time(timestamp({m})[$__range:{RANGE_STEP}])))")


def thresholds(base, *steps):
    return {"mode": "absolute", "steps": [{"color": base, "value": None}] + [{"color": c, "value": v} for v, c in steps]}


def text(**mapping):
    return [{"type": "value", "options": {k: {"text": v, "index": i} for i, (k, v) in enumerate(mapping.items())}}]


# The columns, in order: (column, field or query, field config). Colored
# columns use the status bands, with good values in white rather than green.
COLORED = {"cellOptions": {"type": "color-text"}}
# The switch and port carry the link to the port page, colored LINKED_TEXT
# rather than the blue a link would be.
PORT_LINK = {"title": "Open port", "url": "${__data.fields.url}", "oneClick": True}
LINKED = {"custom": COLORED, "color": {"mode": "fixed", "fixedColor": LINKED_TEXT}, "links": [PORT_LINK]}
COLUMNS = [
    ("Switch", "source", {**LINKED, "custom": {**COLORED, "minWidth": 130}}),
    ("DPort", "id", {}),
    # Side is the end (local/remote), Interface the side label (host/media).
    ("Side", "target", {"mappings": text(local="Local", remote="Remote")}),
    ("Port", "port", LINKED),
    ("Interface", "side", {"mappings": text(host="Host", media="Media")}),
    ("Model", "part_number", {}),
    ("Serial", "serial", {}),
    ("Status", "link_status", {"custom": COLORED,
                                 "mappings": [{"type": "value", "options": {"1": {"text": "Up", "color": GREEN, "index": 0},
                                                                            "0": {"text": "Down", "color": RED, "index": 1}}}]}),
    ("Op. State", "operation_mode", {"custom": COLORED,
                                     "mappings": [{"type": "value", "options": {m: {"text": a, "color": c, "index": i}
                                                                                for i, (m, a, c) in enumerate(OP_STATES)}}]}),
    ("Rating", "rating_score", {"decimals": 0, "custom": COLORED, "thresholds": thresholds(RED, (60, YELLOW), (80, GOOD_WHITE))}),
    # The flag chip count, coded for its color by credo:lf:flags
    # (prometheus/rules.yml): 100 for a warning or 200 for an alarm, plus the count.
    ("Flags", newest("credo:lf:flags"), {"custom": COLORED, "mappings": [{"type": "value", "options": {
        "0": {"text": "–", "color": GRAY, "index": 0},
        **{str(100 * s + n): {"text": str(n), "color": c, "index": 100 * s + n} for s, c in ((1, YELLOW), (2, RED)) for n in range(1, 17)}}}]}),
    ("Pre-FEC BER", "pre_fec_ber", {"unit": "sci", "decimals": 2, "custom": COLORED,
                                    "thresholds": thresholds(GOOD_WHITE, (1e-8, YELLOW), (1e-5, RED))}),
    ("Post-FEC Err", "post_fec_errors", {"decimals": 0, "custom": COLORED, "thresholds": thresholds(GOOD_WHITE, (1, RED))}),
    ("FEC Bin", "fec_bin_max", {"decimals": 0, "custom": COLORED, "thresholds": thresholds(GOOD_WHITE, (8, YELLOW), (13, RED)),
                                "mappings": [{"type": "value", "options": {"16": {"text": "U", "index": 0}}}]}),
    ("SNR", "snr", {"decimals": 1, "custom": COLORED, "thresholds": thresholds(RED, (14.5, YELLOW), (18, GOOD_WHITE))}),
    ("LTP", "ltp", {"decimals": 1}),
    ("MPI", "mpi", {"decimals": 1}),
    ("Temp", "temperature", {"unit": "celsius", "decimals": 1, "custom": COLORED,
                             "thresholds": thresholds(GOOD_WHITE, (75, YELLOW), (80, RED))}),
    ("Voltage", "voltage", {"unit": "volt", "decimals": 2}),
    ("RX Pwr Min", "optical_rx_power_min", {"unit": "suffix: dBm", "decimals": 1}),
    ("RX Pwr Max", "optical_rx_power_max", {"unit": "suffix: dBm", "decimals": 1}),
    ("Link Flaps", "link_down_counter", {"decimals": 0}),
    # In days; under a day it reads "< 1d", since one unit can't also give
    # hours or minutes.
    ("Link Up", f"{newest('link_up_time')} / 86400", {"unit": "suffix:d", "decimals": 0, "mappings": [
        {"type": "range", "options": {"from": 0, "to": 0.99999, "result": {"text": "< 1d", "index": 0}}}]}),
    ("Data Age", data_age(), {"unit": "s", "decimals": 0, "custom": COLORED, "thresholds": thresholds(GOOD_WHITE, (900, GRAY)),
                              "mappings": [{"type": "range", "options": {"from": 0, "to": 9.999, "result": {"text": "< 10s", "index": 0}}}]}),
]
LABEL_FIELDS = ["source", "port", "id", "target", "side", "part_number", "serial", "operation_mode"]


def table():
    # With no link in view the columns still show (with_placeholder).
    targets = [target("info", with_placeholder(info(), [*LABEL_FIELDS, "url"]), fmt="table")]
    names = {"Value #info": "order"}
    for i, (column, field, _) in enumerate(COLUMNS):
        if field in LABEL_FIELDS:
            names.setdefault(field, column)
            continue
        expr = field if " " in field or "(" in field else newest(field)
        ref = f"c{i:02d}"
        targets.append(target(ref, expr, fmt="table"))
        names[f"Value #{ref}"] = column
    order = {c: i for i, (c, _, _) in enumerate(COLUMNS)}
    keep = set(names) | {"url"}
    overrides = [override("byName", column, **{k.replace(".", "__"): v for k, v in _flat(config).items()})
                 for column, _, config in COLUMNS if config]
    overrides += [override("byName", f, custom__hidden=True) for f in ("url", "order")]
    return panel(
        # Short enough that the pager below it lands above the fold; the table
        # scrolls a page's rows inside itself.
        "table", "", 0, 0, 24, 20, targets,
        transformations=[
            # Only the first query is filtered (the rest would each repeat the
            # filters): a row it left out has no url.
            {"id": "merge", "options": {}},
            DROP_PLACEHOLDER,
            {"id": "filterByValue", "options": {"type": "include", "match": "all", "filters": [
                {"fieldName": "url", "config": {"id": "isNotNull", "options": {}}}]}},
            {"id": "convertFieldType", "options": {"conversions": [{"targetField": "port", "destinationType": "number"},
                                                                    {"targetField": "id", "destinationType": "number"}], "fields": {}}},
            # The rest of each series' labels (job, instance, the raw interface...).
            {"id": "filterFieldsByName", "options": {"include": {"names": sorted(keep)}}},
            {"id": "organize", "options": {"renameByName": names, "indexByName": {**{f: order.get(c, 98) for f, c in names.items()}, "url": 99}}},
            # The Columns picker, which leaves the url the rows link through and
            # the order they sort by.
            {"id": "filterFieldsByName", "options": {"include": {"pattern": "^(url|order|${columns:regex})$"}}},
            # By port, end, side and dport (see ordered), then by switch where they tie.
            {"id": "sortBy", "options": {"fields": {}, "sort": [{"field": "order"}]}},
        ],
        fieldConfig={"defaults": {"color": {"mode": "thresholds"}, "thresholds": thresholds(TEXT), "mappings": [],
                                  # Narrow enough for all the columns across the page.
                                  "custom": {"align": "left", "filterable": True, "minWidth": 50, "cellOptions": {"type": "auto"}}},
                     "overrides": overrides},
        options={"showHeader": True, "cellHeight": "sm"},
    )


def _flat(config, prefix=""):
    """Field config as override properties: custom.cellOptions and the like."""
    out = {}
    for k, v in config.items():
        if k == "custom" and isinstance(v, dict):
            out.update(_flat(v, "custom."))
        else:
            out[prefix + k] = v
    return out


def link_finder():
    grid = table()
    every = {"multi": True, "include_all": True, "all_value": ".*"}
    variables = [
        query_var("switch", "Switch", "label_values(credo_telemetry_link_status, source)", **every),
        custom_var("target", "Side", [("Local", "local"), ("Remote", "remote")], include_all=True),
        custom_var("side", "Interface", [("Host", "host"), ("Media", "media")], include_all=True),
        query_var("port", "Port", 'label_values(credo:dc:rating_score{source=~"$switch"}, port)', sort=3, **every),
        query_var("dport", "DPort", 'label_values(credo:dc:rating_score{source=~"$switch"}, id)', sort=3, **every),
        custom_var("status", "Status", [("Any", ">= 0"), ("Up only", "== 1"), ("Down only", "== 0")]),
        custom_var("opstate", "Op. State", [(m.title(), m) for m, _, _ in OP_STATES], include_all=True),
        textbox_var("serial", "Serial"),
        textbox_var("model", "Model"),
        *[custom_var(var, label, FLAG_OPTIONS) for var, label, *_ in FLAG_GROUPS],
        custom_var("columns", "Columns", [(c, c) for c, _, _ in COLUMNS], include_all=True),
    ]
    keep = [v["name"] for v in variables] + ["per_page"]
    # Keep first-load light: fixed 25 rows per page for Link Finder.
    variables += pager_vars(rows(), 25, options=(25,))
    pager_panels, pager_extra_vars = pager(0, 20, 24, UID_LINK_FINDER, keep, "DPorts")
    variables += pager_extra_vars
    panels = [grid, *pager_panels]
    # Numbered (see telemetry.py).
    dash = dashboard(UID_LINK_FINDER, "4 - Link Finder", panels, variables, time_from="now-6h")
    return dash


PAGES = [(OUT_CREDO, "link-finder.json", link_finder)]


if __name__ == "__main__":
    write(PAGES)
