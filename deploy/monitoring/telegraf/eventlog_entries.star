# Event-log entries for the Device Events dashboard: each entry goes out once
# more as a credo_eventlogentry metric whose value is the time it was captured
# (ms), so the dashboard can keep to its time range and page newest first by
# Captured At. Its labels are the entry's, with the event id among them, since
# the value is taken.
#
# credo_eventlog itself passes through untouched (Device Events' and Telemetry
# Events' own Module variable reads it). An entry with no capture time isn't
# copied, since it has nothing to be placed by.

load("time.star", "time")


def apply(metric):
    captured = None
    for k, v in list(metric.tags.items()) + list(metric.fields.items()):
        if k.endswith("capture_timestamp") and type(v) == "string" and v:
            captured = v
    if captured == None:
        return metric
    e = Metric("credo_eventlogentry")
    for k, v in metric.tags.items():
        e.tags[k] = v
    for k, v in metric.fields.items():
        # String fields become labels on the way out; the numeric event id
        # joins them as a string.
        e.fields[k] = v if type(v) == "string" else str(v)
    e.fields["captured"] = time.parse_time(captured).unix_nano // 1000000
    e.time = metric.time
    return [metric, e]
