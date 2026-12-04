"""Time-series charts and the stat headers above them, shared by the
Datacenter trends and the Port cards."""

from common import TEXT, override, panel, target


def timeseries(title, x, y, w, h, targets, unit="none", overrides=(), calcs=("lastNotNull",), fill=0, log=False,
               soft_min=None, soft_max=None, legend=True, **defaults):
    """A trend line. soft_min/soft_max are the range the y axis always covers,
    widening for data outside it (like Chart.js's suggestedMin/suggestedMax);
    min/max (in defaults) are hard limits.

    Grafana applies soft limits to a linear axis only. On a log one they are
    two invisible constant lines instead, which the axis then has to span: a
    hard limit would clip a BER past it, and those are the ones worth seeing.
    """
    custom = {"lineWidth": 2, "fillOpacity": fill, "showPoints": "never", "spanNulls": True}
    targets, overrides = list(targets), list(overrides)
    if log:
        custom["scaleDistribution"] = {"type": "log", "log": 10}
        unseen = {"legend": True, "tooltip": True, "viz": False}
        for ref, bound in (("LO", soft_min), ("HI", soft_max)):
            if bound is not None:
                targets.append(target(ref, f"vector({bound:g})", f"axis {ref}", instant=False))
                overrides.append(override("byName", f"axis {ref}", custom__lineWidth=0, custom__hideFrom=unseen,
                                          color={"mode": "fixed", "fixedColor": "transparent"}))
    else:
        if soft_min is not None:
            custom["axisSoftMin"] = soft_min
        if soft_max is not None:
            custom["axisSoftMax"] = soft_max
    return panel(
        "timeseries", title, x, y, w, h, targets,
        fieldConfig={"defaults": {"unit": plain(unit), "color": {"mode": "palette-classic"}, "custom": custom, "mappings": [], **defaults}, "overrides": list(overrides)},
        options={"legend": {"displayMode": "list", "placement": "bottom", "showLegend": legend, "calcs": list(calcs)}, "tooltip": {"mode": "multi", "sort": "none"}},
    )


def plain(unit):
    """Numbers on cards and axes: bare, with the unit in the title ("SNR (dB)"), and a BER in scientific notation. Grafana
    would otherwise label every tick "30.0 dB"."""
    return "sci" if unit == "sci" else "none"


def trend_header(title, x, y, w, h, targets, unit, decimals, overrides, value_size=22, titled=False):
    """A card's header: the current values above the chart below it (HOST/MEDIA, CURRENT, RX MIN/RX MAX on the trends; CURRENT/MIN/MAX and the
    like on a port), which also name the lines there, so the chart carries no
    legend of its own. Grafana only places a legend below or beside a chart,
    hence a panel of its own. Its queries run instant: only the latest value is
    wanted, not the whole range of it.
    """
    instant = [dict(t, instant=True, range=False) for t in targets]
    return panel(
        "stat", title if titled else "", x, y, w, h, instant, transparent=not titled,
        fieldConfig={"defaults": {"unit": plain(unit), "decimals": decimals, "mappings": [], "color": {"mode": "fixed", "fixedColor": TEXT}}, "overrides": list(overrides)},
        options={
            # "vertical" lays the lines out in columns -- one to each side of the
            # card; "horizontal" stacks them into rows.
            "colorMode": "value", "graphMode": "none", "justifyMode": "center", "textMode": "value_and_name",
            "orientation": "vertical", "text": {"titleSize": 11, "valueSize": value_size},
            "reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False},
        },
    )
