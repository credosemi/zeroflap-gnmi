#!/usr/bin/env python3
"""Analytics: Switch Level Metrics and Link Level Metrics: the picked metrics
over time, one chart each, stacked.

Switch Level aggregates each switch's links: per link over a trailing window,
then across the links, by the picked aggregation. Link Level draws every
picked link's own samples. There is no Max Samples setting: Grafana picks the
step from the chart's width.
"""

from common import (
    DS, OUT_ANALYTICS, UID_LINK_METRICS, UID_SWITCH_METRICS, custom_var, dashboard, override, panel, query_var,
    target, textbox_var, write,
)

# (label, field, axis title, axis). The axis is a suggested range as Grafana's
# soft limits (the range always shown, widening for data outside it), and
# "min" a hard floor.
METRICS = [
    ("Rating Score", "rating_score", "Score", {"min": 0, "custom.axisSoftMax": 100}),
    ("SNR", "snr", "dB", {"custom.axisSoftMin": 0, "custom.axisSoftMax": 30}),
    ("LTP", "ltp", "dB", {"custom.axisSoftMin": 0, "custom.axisSoftMax": 70}),
    ("Temperature", "temperature", "°C", {"custom.axisSoftMin": 20, "custom.axisSoftMax": 65}),
    ("Pre-FEC BER", "pre_fec_ber", "BER", {"custom.scaleDistribution": {"type": "log", "log": 10}, "unit": "sci"}),
    ("FEC Bin", "fec_bin_max", "Bin", {"min": 0, "custom.axisSoftMax": 10}),
    ("Post-FEC Errors", "post_fec_errors", "Errors", {"custom.axisSoftMin": 0, "custom.axisSoftMax": 1}),
    ("MPI", "mpi", "MPI", {"custom.axisSoftMin": 0, "custom.axisSoftMax": 1}),
    ("Voltage", "voltage", "V", {"custom.axisSoftMin": 0, "custom.axisSoftMax": 4}),
    ("Optical Power (Min)", "optical_rx_power_min", "dBm", {"custom.axisSoftMin": 0, "custom.axisSoftMax": 3}),
    ("Optical Power (Max)", "optical_rx_power_max", "dBm", {"custom.axisSoftMin": 0, "custom.axisSoftMax": 3}),
    ("Link Flaps", "link_down_counter", "Count", {"custom.axisSoftMin": 0, "custom.axisSoftMax": 3}),
]
# Link Level has one Optical Power, the minimum.
LINK_METRICS = [m for m in METRICS if m[1] != "optical_rx_power_max"]
DEFAULT = ("snr", "temperature", "pre_fec_ber", "fec_bin_max")
# Soft limits apply to a linear axis only; BER's log one spans two invisible
# constant lines instead (see charts.timeseries), drawn on its chart alone.
BER_SPAN = (1e-13, 1e-5)
# The Aggregation: per link over the window, then across the links. Total
# takes each link's newest value once. Each is the
# opening of the query, which a query variable carries: a custom one can't
# hold the commas.
AGGREGATIONS = [
    ("Median", "quantile by (source) (0.5, quantile_over_time(0.5, "),
    ("Mean", "avg by (source) (avg_over_time("),
    ("Min", "min by (source) (min_over_time("),
    ("Max", "max by (source) (max_over_time("),
    ("Total", "sum by (source) (last_over_time("),
]
SIDE_SEL = 'target=~"$target", side=~"$side"'


def metric_var(metrics):
    """The Metrics select: which charts there are. Each value is the field."""
    return {
        "name": "metric", "label": "Metrics", "type": "custom", "hide": 0, "multi": True, "includeAll": False,
        "query": ",".join(f"{label} : {field}" for label, field, _, _ in metrics),
        "current": {"text": [l for l, f, _, _ in metrics if f in DEFAULT], "value": list(DEFAULT)},
        "options": [{"text": label, "value": field, "selected": field in DEFAULT} for label, field, _, _ in metrics],
    }


def aggregation_var():
    # Read back from labels, which can hold what a custom variable can't, in
    # the order the query lists them.
    q = " or ".join(f'label_replace(label_replace(label_replace(vector({i}), "i", "{i}", "", ""), "t", "{t}", "", ""), "v", "{v}", "", "")'
                    for i, (t, v) in enumerate(AGGREGATIONS))
    return {"name": "agg", "label": "Aggregation", "type": "query", "hide": 0, "datasource": DS,
            "definition": f"query_result({q})", "query": {"query": f"query_result({q})", "refId": "agg"},
            "regex": r'/t="(?<text>[^"]+)",\s*v="(?<value>[^"]+)"/', "refresh": 1, "sort": 0,
            "multi": False, "includeAll": False,
            "current": {"text": AGGREGATIONS[0][0], "value": AGGREGATIONS[0][1]}}


def is_metric(field):
    """Data only while the repeated chart is that metric's: the charts are one
    panel repeated, and this is how one of them gets lines of its own."""
    return f'(label_replace(vector(1), "m", "$metric", "", "") and on(m) label_replace(vector(1), "m", "{field}", "", ""))'


def chart(targets, metrics, name):
    """One chart per picked metric, stacked, each with its own axis. Every
    series' name ends in |field, which the metric's override
    matches and then replaces with name."""
    unseen = {"legend": True, "tooltip": True, "viz": False}
    targets = list(targets) + [target(ref, f"vector({bound:g}) and on() {is_metric('pre_fec_ber')}", f"axis {ref}", instant=False)
                               for ref, bound in zip(("LO", "HI"), BER_SPAN)]
    overrides = [override("byRegexp", f".*\\|{field}$", displayName=name, custom__axisLabel=title,
                          **{k.replace(".", "__"): v for k, v in axis.items()})
                 for _, field, title, axis in metrics]
    # On BER's axis (same scale, unit and title), or they'd draw one of their own.
    title, ber = next((t, axis) for _, field, t, axis in metrics if field == "pre_fec_ber")
    overrides.append(override("byRegexp", "^axis (LO|HI)$", custom__lineWidth=0, custom__hideFrom=unseen,
                              color={"mode": "fixed", "fixedColor": "transparent"}, custom__axisLabel=title,
                              **{k.replace(".", "__"): v for k, v in ber.items()}))
    p = panel("timeseries", "${metric:text}", 0, 0, 24, 8, targets,
              fieldConfig={"defaults": {"unit": "none", "color": {"mode": "palette-classic"}, "mappings": [],
                                        "custom": {"lineWidth": 2, "fillOpacity": 0, "showPoints": "never", "spanNulls": True,
                                                   "axisPlacement": "left"}},
                           "overrides": overrides},
              # Below: Grafana's time series puts a legend below or to the right only.
              options={"legend": {"displayMode": "list", "placement": "bottom", "showLegend": True, "calcs": []},
                       "tooltip": {"mode": "multi", "sort": "none"}},
              repeat="metric", repeatDirection="v", maxDataPoints=400)
    return p


def common_vars(metrics):
    every = {"multi": True, "include_all": True, "all_value": ".*"}
    # With an All, as Telemetry's and Link Finder's: the link bar carries their
    # All here, which with no All of its own matches nothing. Still opens on
    # Local and Media.
    return [
        query_var("switch", "Switches", "label_values(credo_telemetry_link_status, source)", **every),
        metric_var(metrics),
        dict(custom_var("target", "Side", [("Local", "local"), ("Remote", "remote")], include_all=True),
             current={"text": ["Local"], "value": ["local"]}),
        dict(custom_var("side", "Interface", [("Media", "media"), ("Host", "host")], include_all=True),
             current={"text": ["Media"], "value": ["media"]}),
    ]


def titled(expr):
    """Side and Interface as the pickers name them, for a series' own name:
    with more than one picked, ${side:text} names them all."""
    for label, values in (("side", ("media", "host")), ("target", ("local", "remote"))):
        for v in values:
            expr = f'label_replace({expr}, "{label}", "{v.title()}", "{label}", "{v}")'
    return expr


def switch_metrics():
    """One line a switch: its links aggregated over the trailing window; Min
    Links blanks a point fewer links back."""
    sel = f'credo_telemetry_$metric{{source=~"$switch", {SIDE_SEL}}}'
    # The per-link window stats don't need raw scrape granularity; sampling them
    # every minute cuts query cost materially on large fleets.
    window = f"{sel}[${{window}}m:1m]"
    expr = (f"(${{agg:raw}}{window}))"
            f" and on(source) (count by (source) (count_over_time({window})) >= ${{min_links}}))")
    targets = [target("A", expr, "{{source}}|$metric", instant=False)]
    variables = common_vars(METRICS) + [
        aggregation_var(),
        textbox_var("window", "Window (min)", "30"),
        # 0: any number of links.
        textbox_var("min_links", "Min Links", "0"),
    ]
    panels = [chart(targets, METRICS, "${__field.labels.source} ${side:text} ${target:text}")]
    # Numbered (see telemetry.py).
    return dashboard(UID_SWITCH_METRICS, "5.2 - Analytics: Switch", panels, variables, time_from="now-6h")


def link_metrics():
    """Each picked link's own samples."""
    sel = f'credo_telemetry_$metric{{source=~"$switch", {SIDE_SEL}, interface=~"[^0-9]*($port)", id=~"$dport"}}'
    expr = titled(f'label_replace(max by (source, interface, id, side, target) ({sel}), "port", "$1", "interface", "[^0-9]*([0-9]+).*")')
    targets = [target("A", expr, "{{source}}:{{port}}/dp{{id}}|$metric", instant=False)]
    every = {"multi": True, "include_all": True, "all_value": ".*"}
    variables = common_vars(LINK_METRICS)
    variables[2:2] = [
        # Opens on port 4, dport 0.
        dict(query_var("port", "Ports", 'label_values(credo:dc:rating_score{source=~"$switch"}, port)', sort=3, **every),
             current={"text": ["4"], "value": ["4"]}),
        dict(query_var("dport", "DPorts", 'label_values(credo:dc:rating_score{source=~"$switch"}, id)', sort=3, **every),
             current={"text": ["0"], "value": ["0"]}),
    ]
    panels = [chart(targets, LINK_METRICS,
                    "${__field.labels.source}:${__field.labels.port}/dp${__field.labels.id} ${__field.labels.side} ${__field.labels.target}")]
    # Numbered (see telemetry.py).
    return dashboard(UID_LINK_METRICS, "5.1 - Analytics: Link", panels, variables, time_from="now-6h")


PAGES = [(OUT_ANALYTICS, "link-level-metrics.json", link_metrics),
         (OUT_ANALYTICS, "switch-level-metrics.json", switch_metrics)]


if __name__ == "__main__":
    write(PAGES)
