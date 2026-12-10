"""The Metric dropdown and what each metric reads, shared by Home and
Datacenter."""

from common import BLUE, GRAY, GREEN, ORANGE, RED, custom_var, override, panel, query_var, target

# The Metric dropdown, in order. Per metric:
#   field  the credo:dc:<field> recording rule it reads
#   worst  how one port's dports collapse to the single number a Home card cell
#          shows; None draws no number at all
#   fmt    the unit for fields whose numbers read differently from the rounded
#          default
#          "scale" divides the value first, for a unit the raw seconds don't
#          reach: Grafana's own seconds unit climbs to "4 week" rather than
#          staying in days.
SELECT = "select"
SCI, RX = {"unit": "sci", "decimals": 1}, {"unit": "none", "decimals": 1}
SECS, DAYS = {"unit": "s", "decimals": 0}, {"unit": "suffix:d", "decimals": 0, "scale": 86400}
METRICS = [
    # The default: Rating Score colors with no numbers over them.
    ("Select Metric", SELECT, None, None),
    ("Rating Score", "rating_score", "min", None),
    ("SNR", "snr", "min", None),
    ("Temperature", "temperature", "max", None),
    ("Optical Power", "optical_rx_power_max", "spread", RX),
    ("BER", "pre_fec_ber", "max", SCI),
    ("FEC Bin", "fec_bin_max", "max", None),
    ("Data Age", "data_age", "min", SECS),
    ("Link Flaps", "link_down_counter", "max", None),
    ("Link Uptime", "link_up_time", "min", DAYS),
    ("Flag Count", "flags", "max", None),
]
FORMATTED = {field: fmt for _, field, _, fmt in METRICS if fmt}
# Rx power is worst furthest from mid-range in either direction, so its dports
# don't collapse with a plain min/max.
RX_MID = (-5.0 + 4.3) / 2
MODE_MAPPINGS = [
    {
        "type": "value",
        "options": {
            "0": {"text": "DWN", "color": RED, "index": 0},
            "1": {"text": "PRV", "color": GRAY, "index": 1},
            "2": {"text": "DBG", "color": ORANGE, "index": 2},
            "3": {"text": "STG", "color": BLUE, "index": 3},
            "4": {"text": "PRD", "color": GREEN, "index": 4},
        },
    }
]
# Queries match the switch with =~ "$switch": on Home the variable is
# multi-valued, so Grafana regex-escapes it (10\.0\.0\.1), which = never matches.
MODE_QUERY ='round(quantile(0.5, max by (interface) (credo:dc:operation_mode{source=~"$switch"})))'


def is_metric(field):
    """Data only while the Metric variable selects this field."""
    return f'(label_replace(vector(1), "m", "$metric", "", "") and on(m) label_replace(vector(1), "m", "{field}", "", ""))'


def metric_targets(ref, sel, legend, wrap="{}", select=False):
    """Targets for whichever $metric is selected; only one of them returns data.

    The plain query skips the FORMATTED fields, and each of those has its own
    query (refId <ref>_<field>) that matches only while it is selected, so
    metric_overrides can give it its unit. Select Metric is skipped as well
    unless select is set: it labels no cell of its own, but the card's stats
    pass select=True to keep showing Rating Score's.
    """
    special = "|".join(FORMATTED if select else [*FORMATTED, SELECT])
    out = [target(ref, wrap.format(f'{{__name__="credo:dc:${{metric}}", __name__!~"credo:dc:({special})", {sel}}}'), legend)]
    for field, fmt in FORMATTED.items():
        out.append(target(f"{ref}_{field}", wrap.format(scaled(f'{{__name__="credo:dc:${{metric}}", __name__="credo:dc:{field}", {sel}}}', fmt.get("scale"))), legend))
    return out


def scaled(expr, scale):
    return f"({expr}) / {scale}" if scale else expr


def worst_dport_targets(ref, sel, legend):
    """The number over a Home card's port cell: its worst dport's value, which
    is where the cell's color comes from too.

    Metrics disagree on which dport is the worst one (lowest, highest, or
    furthest from mid-range) and the formatted ones each need their own frame to carry a
    unit, so every (rule, unit) group gets one query. The __name__ pair leaves
    all but the selected metric's group empty, and Select Metric is in no group
    at all, so its cells keep their blank fallback text.
    """
    groups = {}
    for _, field, worst, fmt in METRICS:
        if worst:
            key = (worst, fmt["unit"], fmt["decimals"], fmt.get("scale")) if fmt else (worst, None, None, None)
            groups.setdefault(key, []).append(field)

    targets, overrides = [], []
    for i, ((worst, unit, decimals, scale), fields) in enumerate(groups.items()):
        ref_id = f"{ref}{i}"
        pick = scaled(f'{{__name__="credo:dc:${{metric}}", __name__=~"credo:dc:({"|".join(fields)})", {sel}}}', scale)
        if worst == "spread":
            # Whichever of the dports' extremes sits further from RX_MID: their
            # sum passes 2 * RX_MID exactly when the top one is the further.
            hi, lo, mid2 = f"max by (target, port) ({pick})", f"min by (target, port) ({pick})", f"{2 * RX_MID:g}"
            expr = f"(({hi}) + ({lo}) >= bool {mid2}) * ({hi}) + (({hi}) + ({lo}) < bool {mid2}) * ({lo})"
        else:
            expr = f"{worst} by (target, port) ({pick})"
        targets.append(target(ref_id, expr, legend))
        if unit:
            overrides.append(override("byFrameRefID", ref_id, unit=unit, decimals=decimals))
    return targets, overrides


def metric_overrides(ref):
    return [
        {"matcher": {"id": "byFrameRefID", "options": f"{ref}_{field}"}, "properties": [{"id": "unit", "value": f["unit"]}, {"id": "decimals", "value": f["decimals"]}]}
        for field, f in FORMATTED.items()
    ]


def mode_stat(x, y, w, h):
    return panel(
        "stat", "", x, y, w, h,
        [target("A", MODE_QUERY, "mode")],
        transparent=True,
        fieldConfig={"defaults": {"mappings": MODE_MAPPINGS, "color": {"mode": "thresholds"}, "thresholds": {"mode": "absolute", "steps": [{"color": GRAY, "value": None}]}}, "overrides": []},
        # background_solid, not background: a flat fill like the Datacenter
        # card's mode badge, which Grafana's gradient background would not match.
        options={"colorMode": "background_solid", "graphMode": "none", "justifyMode": "center", "textMode": "value", "text": {"valueSize": 18}, "reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False}},
    )


SWITCH_VAR = query_var("switch", "Switch", "label_values(credo:dc:rating_score, source)")
METRIC_VAR = custom_var("metric", "Metric", [(label, field) for label, field, _, _ in METRICS])
SIDE_VAR = custom_var("side", "Interface", [("Media", "media"), ("Host", "host")])
