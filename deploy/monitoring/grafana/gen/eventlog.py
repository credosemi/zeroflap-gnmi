"""What the Event Logs pair (Device Events and Telemetry Events) share: the
filters and the table."""

from common import (
    DROP_PLACEHOLDER, LINKED_TEXT, UID_PORT, custom_var, override, panel,
    query_var, target, with_placeholder,
)

# The filters both Event Logs pages share, under the names the Port dashboard
# uses for the same things. The link bar carries the current variables along,
# so opening either one from a port arrives filtered to that port, dport and
# side.
#
# Telemetry events are per link and carry the dport (`id`). Device events are
# the modules' own event logs, which are per module (schema revision 2): they
# carry `module` (0 for local; 0..N-1 for a breakout's far ends) and no dport.
# Both pages define both filters, so the tab links keep them across.
_SEL = 'source=~"$switch", interface=~"[^0-9]*($port)", target=~"$target"'
EVENT_SEL = _SEL + ', id=~"$dport"'
DEVICE_EVENT_SEL = _SEL + ', module=~"$module"'


def event_vars(metric, event_label, match=""):
    """The filters; match narrows the events the Event Type list offers."""
    every = {"multi": True, "include_all": True, "all_value": ".*"}
    return [
        query_var("switch", "Switch", "label_values(credo:dc:rating_score, source)", **every),
        query_var("port", "Port", 'label_values(credo:dc:rating_score{source=~"$switch"}, port)', sort=3, **every),
        query_var("dport", "DPort", 'label_values(credo:dc:rating_score{source=~"$switch"}, id)', sort=3, **every),
        query_var("module", "Module", 'label_values(credo_eventlog_entry_event_id{source=~"$switch"}, module)', sort=3, **every),
        custom_var("target", "Side", [("Local", "local"), ("Remote", "remote")], include_all=True),
        query_var("event", "Event Type", f'label_values({metric}{{source=~"$switch"{match}}}, {event_label})', **every),
    ]


def with_port_link(expr, sided):
    """expr with a url label: the port page of the event's link, which a click
    on its row opens. *sided* events (telemetry) open
    their own side's page at their dport; device events are per module and open
    media's page with module passed through as dport."""
    if sided:
        keys = ["source", "port", "id", "target", "side"]
        url = f"/d/{UID_PORT}-$5?var-switch=$1&var-port=$2&var-dport=$3&var-target=$4"
    else:
        keys = ["source", "port", "module", "target"]
        url = f"/d/{UID_PORT}-media?var-switch=$1&var-port=$2&var-dport=$3&var-target=$4"
    names = ", ".join(f'"{k}"' for k in keys)
    pattern = "[|]".join(["([^|]*)"] * len(keys))
    return f'label_replace(label_join({expr}, "link", "|", {names}), "url", "{url}", "link", "{pattern}")'


def event_table(x, y, w, h, expr, order, names, hidden, sort_by, overrides=()):
    """The events, newest first. Every cell links to its row's port page
    (with_port_link); the url itself stays hidden. With no events in view
    the columns still show. The plain columns are LINKED_TEXT rather than the
    blue a linked cell would be; Event and Flags override it with their own."""
    sides = {"local": {"text": "Local", "index": 0}, "remote": {"text": "Remote", "index": 1},
             "host": {"text": "Host", "index": 2}, "media": {"text": "Media", "index": 3}}
    return panel(
        "table", "", x, y, w, h, [target("A", with_placeholder(expr, [*(k for k in order if k != "Value"), "url"]), fmt="table")],
        transformations=[
            DROP_PLACEHOLDER,
            {"id": "organize", "options": {"excludeByName": {k: True for k in [*hidden, "link", "placeholder"]},
                                           "indexByName": {**{k: i for i, k in enumerate(order)}, "url": 99}, "renameByName": names}},
            {"id": "sortBy", "options": {"fields": {}, "sort": [{"field": sort_by, "desc": True}]}},
        ],
        fieldConfig={"defaults": {"custom": {"align": "left", "cellOptions": {"type": "color-text"}, "filterable": True},
                                  "color": {"mode": "fixed", "fixedColor": LINKED_TEXT}, "mappings": [],
                                  "links": [{"title": "Open port", "url": "${__data.fields.url}", "oneClick": True}]},
                     "overrides": [override("byName", n, mappings=[{"type": "value", "options": sides}]) for n in ("Side", "Interface")]
                     + [override("byName", "url", custom__hidden=True)] + list(overrides)},
        options={"showHeader": True, "cellHeight": "sm", "footer": {"show": False}},
    )
