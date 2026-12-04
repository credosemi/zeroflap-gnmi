"""Shared building blocks for the generated dashboards: where each folder's JSON
goes, the dashboard UIDs and the links between them, the palette, panels and
variables, and writing a page module's PAGES."""

import itertools
import json
import pathlib

HERE = pathlib.Path(__file__).resolve().parent
# The main folder's "." subfolder: Switch View and both Port Views, kept out of
# the main numbered list.
OUT_MISC = HERE.parent / "dashboards-misc"
# Its own provisioning provider (dashboards.yml), but folders straight into the
# main folder itself, not a subfolder.
OUT_EVENTS = HERE.parent / "dashboards-eventlogs"
# Home, Telemetry, Link Finder and System Overview sit in the main folder itself.
OUT_CREDO = HERE.parent / "dashboards"
# Its own provisioning provider, but folders straight into the main folder too.
OUT_ANALYTICS = HERE.parent / "dashboards-analytics"

DS = {"type": "prometheus", "uid": "prometheus"}
UID_HOME, UID_SWITCH, UID_PORT = "credo-dc-home", "credo-dc-switch", "credo-dc-port"
UID_DEVICE_EVENTS, UID_TELEMETRY_EVENTS = "credo-dc-device-events", "credo-dc-telemetry-events"
UID_TELEMETRY = "credo-dc-telemetry"
UID_LINK_FINDER = "credo-dc-link-finder"
UID_LINK_METRICS, UID_SWITCH_METRICS = "credo-dc-link-metrics", "credo-dc-switch-metrics"

# The palette: status bands and operation-mode colors.
GREEN, YELLOW, RED, ORANGE, BLUE, GRAY = "#4caf50", "#d1c000", "#ef5350", "#fb8c00", "#42a5f5", "#9e9e9e"
GOOD_WHITE = "#eaf3ff"
TEXT, TEXT_DIM, LINE = "#ffffff", "#a8a8a8", "#4a4a4a"
# A cell carrying a data link renders blue; the tables that link every row
# color their plain columns this instead, leaving the colored ones their own.
LINKED_TEXT = "#9fa3a8"
WELL, CARD, CELL_EMPTY = "#181818", "#1f1f1f", "#333333"

PORTS, ROWS, COLS = 64, 4, 16
DPORTS = (0, 1)
SIDES = ("host", "media")
TARGETS = ("local", "remote")
# The labels that tell one link (a dport's side of one end) from another.
LINK = "source, interface, id, side, target"

# 0 good, 1 warning, 2 critical and 3 stale, as recorded by credo:dc_band:*.
# Only Data Age reaches 3: stale data is grayed out rather than reddened.
BAND = {"mode": "absolute", "steps": [{"color": GREEN, "value": None}, {"color": YELLOW, "value": 1}, {"color": RED, "value": 2}, {"color": GRAY, "value": 3}]}

_ids = itertools.count(1)


def next_id():
    """A panel id, unique within the page being built."""
    return next(_ids)


def target(ref, expr, legend="", instant=True, fmt="time_series"):
    return {"refId": ref, "datasource": DS, "expr": expr, "legendFormat": legend, "instant": instant, "range": not instant, "format": fmt}


def override(matcher, options, **props):
    return {"matcher": {"id": matcher, "options": options}, "properties": [{"id": k.replace("__", "."), "value": v} for k, v in props.items()]}


def panel(type_, title, x, y, w, h, targets=(), **extra):
    return {"id": next_id(), "type": type_, "title": title, "datasource": DS, "gridPos": {"x": x, "y": y, "w": w, "h": h}, "targets": list(targets), **extra}


def link(title, url):
    return {"title": title, "url": url, "oneClick": True, "targetBlank": False}


def with_placeholder(expr, labels):
    """expr or a placeholder series carrying every column's label (as "-"),
    which DROP_PLACEHOLDER then takes out of the table. Grafana keeps a
    table's headers with no rows, but only for the columns some query
    returned, so this is what keeps an empty table's columns."""
    ph = "vector(0)"
    for label in labels:
        ph = f'label_replace({ph}, "{label}", "-", "", "")'
    return f'({expr}) or label_replace({ph}, "placeholder", "1", "", "")'


DROP_PLACEHOLDER = {"id": "filterByValue", "options": {"type": "exclude", "match": "any", "filters": [
    {"fieldName": "placeholder", "config": {"id": "equal", "options": {"value": "1"}}}]}}


def text_panel(content, x, y, w, h, html=False):
    return panel("text", "", x, y, w, h, transparent=True, options={"mode": "html" if html else "markdown", "content": content})


def query_var(name, label, query, *, multi=False, include_all=False, hide=0, sort=1, all_value=None):
    """all_value is what All stands for in a query; unset, Grafana lists every
    option, which for a port filter is a 64-way regex alternation."""
    return {
        "name": name, "label": label, "type": "query", "datasource": DS, "definition": query,
        "query": {"query": query, "refId": name}, "refresh": 2, "regex": "", "sort": sort,
        "multi": multi, "includeAll": include_all, "hide": hide,
        **({"allValue": all_value} if all_value else {}),
        **({"current": {"text": "All", "value": "$__all"}} if include_all else {}),
    }


def custom_var(name, label, options, hide=0, include_all=False):
    """With include_all, a multi-select that starts on All (no filtering)."""
    return {
        "name": name, "label": label, "type": "custom", "hide": hide, "multi": include_all, "includeAll": include_all,
        "query": ",".join(f"{text} : {value}" for text, value in options),
        **({"allValue": ".*", "current": {"text": "All", "value": "$__all"}} if include_all
           else {"current": {"text": options[0][0], "value": options[0][1]}}),
        "options": [{"text": text, "value": value, "selected": i == 0 and not include_all} for i, (text, value) in enumerate(options)],
    }


def textbox_var(name, label, default=""):
    return {"name": name, "label": label, "type": "textbox", "hide": 0, "query": default,
            "current": {"text": default, "value": default}, "options": [{"text": default, "value": default, "selected": True}]}


def dashboard(uid, title, panels, variables, time_from="now-24h"):
    return {
        "uid": uid, "title": title, "editable": True, "graphTooltip": 1,
        "schemaVersion": 39, "version": 1, "refresh": "30s", "timezone": "",
        "time": {"from": time_from, "to": "now"},
        "annotations": {"list": []},
        "templating": {"list": variables},
        "panels": panels,
    }


def color(name, value):
    return override("byName", name, color={"mode": "fixed", "fixedColor": value})


def capitalized(overrides):
    """The same byName overrides, relabelling each line in caps (HOST, MEDIA,
    CURRENT, RX MIN, RX MAX)."""
    return [{"matcher": o["matcher"], "properties": [*o["properties"], {"id": "displayName", "value": o["matcher"]["options"].upper()}]}
            for o in overrides]


def port_xy(port):
    """Column-major grid position: 4 rows, ports counting down each column."""
    col, row = divmod(port - 1, ROWS)
    return col, row


# Without the time range: the Datacenter trends want the month Switch View opens
# on, not whatever window Home was left on (Home's own default is a
# day, which would leave the trends showing a day of a month-long chart).
# Without the metric either: Switch View always opens on Rating Score (its own
# default), regardless of whichever metric Home was left showing.
SWITCH_URL = f"/d/{UID_SWITCH}?var-switch=${{switch}}&var-side=${{side}}"


def port_url(port, dport, tgt, side="${side}"):
    """The port dashboard for that side (media and host lay out differently,
    see port_dashboard), so side picks the uid: "${side}" resolves where the
    link is clicked. Without the time range either: the port page opens on its
    own four hours, not on the month of the switch page it came from."""
    return f"/d/{UID_PORT}-{side}?var-switch=${{switch}}&var-port={port}&var-dport={dport}&var-target={tgt}"


def dumps(dash):
    """Indented JSON with each canvas element on one line (a grid has hundreds)."""
    compact = {}
    for p in dash["panels"]:
        if p["type"] == "canvas":
            elements = p["options"]["root"]["elements"]
            for i, el in enumerate(elements):
                key = f"@@element-{len(compact)}@@"
                compact[key] = json.dumps(el, separators=(",", ":"))
                elements[i] = key
    text = json.dumps(dash, indent=2) + "\n"
    for key, el in compact.items():
        text = text.replace(f'"{key}"', el, 1)
    return text


def write(pages):
    """Build and write each (directory, filename, builder) of a page module's PAGES."""
    global _ids
    for out, filename, build in pages:
        # Ids need only be unique within a dashboard; restarting them keeps a
        # page's JSON the same whether it's built alone or with the others.
        _ids = itertools.count(1)
        out.mkdir(exist_ok=True)
        path = out / filename
        path.write_text(dumps(build()), encoding="utf-8", newline="\n")
        print(f"wrote {path.relative_to(HERE.parent)}")
