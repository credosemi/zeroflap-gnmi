#!/usr/bin/env python3
"""Telemetry Events: the flag changes and link flaps telegraf/telemetry_events.star
detects."""

from common import GREEN, ORANGE, OUT_EVENTS, RED, UID_TELEMETRY_EVENTS, YELLOW, dashboard, override, write
from eventlog import EVENT_SEL, event_table, event_vars, with_port_link
from pager import page_of, pager, pager_vars


def telemetry_events():
    """Flags set and cleared and link flaps, as telegraf/telemetry_events.star
    detects them from the telemetry."""
    # Rating changes aren't events (the rating follows from SNR, FEC and the
    # rest, whose flags log it), so any rating_* event is left out.
    not_rating = ', event_type!~"rating_.*"'
    sel = EVENT_SEL + not_rating + ', event=~"$event"'
    # Each event's value is when it was detected, which is what holds it to the
    # time range: Telegraf keeps listing an event for a while after it happens.
    # `port` is a tag (telegraf/port_number.star, from zf-gnmi's port_id path
    # key), taken as-is: interface names don't always count ports (SONiC's
    # Ethernet0/8/.../504 count lanes).
    expr = f'last_over_time(credo_telemetryevent_time{{{sel}}}[$__range]) >= $__from <= $__to'
    # A cell takes its color from its own value, so Event and Flags carry what
    # colors them (event type and severity; the worst flag on), which their
    # value mappings strip back off.
    expr = f'label_join(label_join({expr}, "event_view", "|", "event", "event_type", "severity"), "flags_view", "|", "flags", "flags_level")'
    expr = with_port_link(expr, sided=True)
    order = ["Value", "source", "port", "id", "target", "event_view", "flags_view", "description"]
    names = {"Value": "Detected At", "source": "Switch", "port": "Port", "id": "DPort", "target": "Side",
             "event_view": "Event", "flags_view": "Flags", "description": "Description"}
    hidden = ["Time", "__name__", "job", "instance", "interface", "side", "event", "event_type", "severity", "flags", "flags_level",
              "metric", "value_prev", "value_current", "detected_at"]
    overrides = [override("byName", "Detected At", unit="dateTimeAsIso"),
                 colored("Event", [(r"\|flag_set\|alarm", RED), (r"\|flag_set\|.*", YELLOW),
                                   (r"\|flag_clear\|.*", GREEN), (r"\|link_flap\|.*", ORANGE), (r"\|.*", None)]),
                 colored("Flags", [(r"\|alarm", RED), (r"\|(warning)?", YELLOW)], none=("–", GREEN))]
    variables = event_vars("credo_telemetryevent_time", "event", not_rating)
    keep = [v["name"] for v in variables] + ["per_page"]
    # Newest first.
    variables += pager_vars(expr, 100)
    pager_panels, pager_extra_vars = pager(0, 20, 24, UID_TELEMETRY_EVENTS, keep, "events")
    variables += pager_extra_vars
    # Short enough that the pager below it lands above the fold; the table
    # scrolls a page's rows inside itself.
    panels = [event_table(0, 0, 24, 20, page_of(expr), order, names, hidden, "Detected At", overrides),
              *pager_panels]
    # Numbered (see telemetry.py).
    return dashboard(UID_TELEMETRY_EVENTS, "3.2 - Event Logs: Telemetry", panels, variables, time_from="now-6h")


def colored(column, rules, none=None):
    """Color a joined column by what follows its text: rules are (suffix
    pattern, color) in order: for Event, a flag set yellow (red for an alarm),
    cleared green, a link flap orange; for Flags, the worst flag on. *none* is the text and color for an
    empty text. Events logged before Telegraf sent severities color as their
    type alone."""
    mappings = []
    if none:
        mappings.append({"type": "regex", "options": {"pattern": r"^\|.*$",
                                                      "result": {"text": none[0], "color": none[1], "index": 0}}})
    for suffix, color in rules:
        result = {"text": "$1", "index": len(mappings)}
        if color:
            result["color"] = color
        mappings.append({"type": "regex", "options": {"pattern": f"^(.+){suffix}$", "result": result}})
    return override("byName", column, custom__cellOptions={"type": "color-text"}, mappings=mappings)


PAGES = [(OUT_EVENTS, "telemetry-events.json", telemetry_events)]


if __name__ == "__main__":
    write(PAGES)
