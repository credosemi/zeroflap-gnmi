#!/usr/bin/env python3
"""Device Events: the event-log entries zf-gnmi reads off each module."""

from common import OUT_EVENTS, UID_DEVICE_EVENTS, dashboard, override, write
from eventlog import event_table, event_vars, with_port_link
from pager import page_of, pager, pager_vars

# The events listed: zf-gnmi's name for each, and the code it's shown as.
# The filter offers these alone and starts on all of them, so Epoch Time (the
# module clock being set, every time-sync) and the rest never show.
EVENT_CODES = [
    ("MCU Temperature", "MOD_TEMP"),
    ("MCU Voltage", "MOD_VLTG"),
    ("Module Reset", "MOD_RST"),
    ("Optical Power Alarm", "OPT_PWR_ALM"),
    ("DSP Cmd Timeout", "DSP_CMD_TMT"),
    ("DSP LOS", "DSP_LOS"),
    ("DSP LOL", "DSP_LOL"),
    ("DSP pre FEC BER", "DSP_PREFEC_BER"),
    ("DSP FEC Bin", "DSP_FEC_BIN"),
    ("Firmware Update", "FW_UPG"),
]


def device_events():
    """The modules' own event logs."""
    # Device events are per module; this dashboard treats module as dport for
    # filtering and display, matching the port page and Telemetry Events.
    sel = 'source=~"$switch", interface=~"[^0-9]*($port)", target=~"$target", module=~"$dport", entry_event=~"$event"'
    # Each entry as telegraf/eventlog_entries.star sends it, once, valued by
    # when it was captured: that holds it to the time range and pages it newest
    # first. An entry read again comes back with a new capture time, so one row
    # per entry by what identifies it: the module, its index, the event and the
    # device's own timestamp. The newest capture stands.
    identity = "source, interface, target, module, uid, entry_event, entry_timestamp"
    captured = f"last_over_time(credo_eventlogentry_captured{{{sel}}}[$__range]) >= $__from <= $__to"
    # `port` is a real tag (telegraf/port_number.star, from zf-gnmi's port_id
    # path key), not parsed out of the interface name: the name is the port
    # number only where it counts ports -- not on SONiC, whose
    # Ethernet0/8/.../504 count lanes.
    expr = f'topk by ({identity}) (1, {captured})'
    # Details prefer zf-gnmi's decoded text (entry_detail*_desc), falling back
    # to the raw word and finally "—". Built as labels of their own so the
    # columns are there even when no entry in view has a decoding.
    for n in (1, 2, 3, 4):
        expr = f'label_replace({expr}, "detail{n}", "—", "", "")'
        expr = f'label_replace({expr}, "detail{n}", "$1", "entry_detail{n}", "(.+)")'
        expr = f'label_replace({expr}, "detail{n}", "$1", "entry_detail{n}_desc", "(.+)")'
    expr = f'label_replace({expr}, "id", "$1", "module", "(.*)")'
    expr = with_port_link(expr, sided=False)
    order = ["Value", "entry_timestamp", "source", "port", "id", "target", "entry_event", "detail1", "detail2", "detail3", "detail4"]
    names = {"Value": "Captured At", "entry_timestamp": "Event Timestamp", "source": "Switch", "port": "Port",
             "id": "DPort", "target": "Side", "entry_event": "Event", "detail1": "Detail 1",
             "detail2": "Detail 2", "detail3": "Detail 3", "detail4": "Detail 4"}
    hidden = ["Time", "__name__", "job", "instance", "path", "interface", "port_id", "entry_capture_timestamp", "entry_operation_mode",
              "module", "uid", "entry_event_id", "entry_detail1", "entry_detail2", "entry_detail3", "entry_detail4",
              "entry_detail1_desc", "entry_detail2_desc", "entry_detail3_desc", "entry_detail4_desc"]
    variables = event_vars("credo_eventlogentry_captured", "entry_event")
    for var in variables:
        if var["name"] == "module":
            var["hide"] = 2
    # The Event Type filter is EVENT_CODES, its All being those events
    # (the names hold nothing a regex would read specially).
    names_only = "|".join(name for name, _ in EVENT_CODES)
    variables[-1] = {
        "name": "event", "label": "Event Type", "type": "custom", "hide": 0, "multi": True, "includeAll": True,
        "allValue": f"({names_only})", "query": ",".join(f"{code} : {name}" for name, code in EVENT_CODES),
        "current": {"text": "All", "value": "$__all"},
        "options": [{"text": code, "value": name, "selected": False} for name, code in EVENT_CODES],
    }
    keep = [v["name"] for v in variables] + ["per_page"]
    variables += pager_vars(expr, 100)
    # Shown by its code, in the row's own color.
    codes = {name: {"text": code, "index": i} for i, (name, code) in enumerate(EVENT_CODES)}
    overrides = [override("byName", "Captured At", unit="dateTimeAsIso"),
                 override("byName", "Event", mappings=[{"type": "value", "options": codes}])]
    pager_panels, pager_extra_vars = pager(0, 20, 24, UID_DEVICE_EVENTS, keep, "logs")
    variables += pager_extra_vars
    # Short enough that the pager below it lands above the fold; the table
    # scrolls a page's rows inside itself.
    panels = [event_table(0, 0, 24, 20, page_of(expr), order, names, hidden, "Captured At", overrides),
              *pager_panels]
    # Numbered to sort after Datacenter.
    return dashboard(UID_DEVICE_EVENTS, "3 - Event Logs", panels, variables, time_from="now-30d")


PAGES = [(OUT_EVENTS, "device-events.json", device_events)]


if __name__ == "__main__":
    write(PAGES)
