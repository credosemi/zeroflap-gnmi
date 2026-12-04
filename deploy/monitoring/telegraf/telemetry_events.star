# Telemetry events: what changed on a link between two of its samples, for the
# Telemetry Events dashboard:
#
#   link_flap                                link_down_counter went up
#   flag_set / flag_clear                    a module flag condition, or a rating
#                                            category, came on or went off
#
# A rating_score move is not an event: the rating follows from SNR, FEC and the
# rest, whose own flags already log the change.
#
# Each event goes out once as a credo_telemetryevent metric whose value is the
# time it was detected (ms) and whose details are string fields, which become
# labels; see telegraf.conf for how it reaches Prometheus.
#
# The last logged state is kept in memory, so the first sample of each link
# after Telegraf starts is only a baseline. A flag already on then never logs
# its assert, though its deassert still logs, and a restart doesn't log a flag
# twice.

load("time.star", "time")

# "port" rides along so the derived event carries the front-panel port
# number port_number.star put on the source metric; the Telemetry Events
# page reads it as its Port column instead of parsing the interface name,
# which is wrong on SONiC (Ethernet0/8/.../504 count lanes, not ports).
LINK = ("source", "interface", "port", "target", "module", "id", "side")
REGISTERS = ("module_flag", "optical_power_flag", "optical_laser_bias_flag")

# Flags are reconciled at most this often per link (ns), on the newest pair
# only, so a condition that comes and goes within the minute logs nothing.
# Flaps compare every pair.
FLAG_EVERY = 60 * 1000000000

# (metric, event group, condition, register, alarm bit, warning bit, chip
# label), bit 0 being the register's least significant bit (temp high alarm in
# module_flag). Either bit puts the condition on; the alarm names the severity.
CONDITIONS = [
    ("module_temp_high", "Temp", "Module Temp High", "module_flag", 0, 2, "Temp Hi"),
    ("module_temp_low", "Temp", "Module Temp Low", "module_flag", 1, 3, "Temp Lo"),
    ("module_vcc_high", "VCC", "Module Vcc High", "module_flag", 4, 6, "Vcc Hi"),
    ("module_vcc_low", "VCC", "Module Vcc Low", "module_flag", 5, 7, "Vcc Lo"),
    ("optical_tx_high", "Opt Tx", "Optical Tx Power High", "optical_power_flag", 0, 2, "Tx Pwr Hi"),
    ("optical_tx_low", "Opt Tx", "Optical Tx Power Low", "optical_power_flag", 1, 3, "Tx Pwr Lo"),
    ("optical_rx_high", "Opt Rx", "Optical Rx Power High", "optical_power_flag", 4, 6, "Rx Pwr Hi"),
    ("optical_rx_low", "Opt Rx", "Optical Rx Power Low", "optical_power_flag", 5, 7, "Rx Pwr Lo"),
    ("laser_bias_high", "Laser Bias", "Laser Bias Tx High", "optical_laser_bias_flag", 0, 2, "Bias Hi"),
    ("laser_bias_low", "Laser Bias", "Laser Bias Tx Low", "optical_laser_bias_flag", 1, 3, "Bias Lo"),
]

# Rating categories (lowest_rating_category values): (category, event label,
# chip label).
CATEGORIES = [
    ("EYE_HEIGHT", "Eye Height", "Eye Ht"),
    ("SNR", "SNR", "SNR"),
    ("MPI", "MPI", "MPI"),
    ("PRE_FEC_BER", "Pre-FEC BER", "Pre-FEC BER"),
    ("FEC_BIN_COUNTER", "FEC Bin Counter", "FEC Bin Ctr"),
    ("LINK_DOWN_COUNTER", "Link Down Counter", "Link Dwn Ctr"),
]


def apply(metric):
    # Only the per-link sample carries link_status; eye heights and FEC bins
    # arrive as metrics of their own.
    if "link_status" not in metric.fields:
        return metric
    key = "|".join([metric.tags.get(k, "") for k in LINK])
    curr = sample(metric)
    link = state.get(key)
    if link == None:
        # Baseline: whatever is on already counts as logged.
        logged = {}
        for c in CONDITIONS:
            if severity(curr, c) != None:
                logged[c[0]] = "flag_set"
        for cat in curr["cats"]:
            logged["rating_category:" + cat] = "flag_set"
        state[key] = {"prev": curr, "logged": logged, "checked": metric.time}
        return metric

    prev, logged = link["prev"], link["logged"]
    link["prev"] = curr
    # Counters and rating categories are only reported while the link is up, so only a
    # pair that is up at both ends says anything.
    if not (prev["up"] and curr["up"]):
        return metric

    out = [metric]
    pf, cf = prev["flaps"], curr["flaps"]
    if pf != None and cf != None and cf > pf:
        times = "%d× " % (cf - pf) if cf - pf > 1 else ""
        out.append(event(metric, curr, "link_flap", "link_down_counter", "Link Flap",
                         pf, cf, "Link flapped %s(%d → %d)" % (times, pf, cf)))

    if metric.time - link["checked"] < FLAG_EVERY:
        return out
    link["checked"] = metric.time

    for c in CONDITIONS:
        now = severity(curr, c)
        # A deassert has no bit left to name the severity by; the last sample does.
        sev = now or severity(prev, c)
        what = "%s %s flag" % (c[2], sev) if sev else "%s flag" % c[2]
        e = reconcile(metric, curr, logged, c[0], c[1] + " Flag", what, now != None, (sev or "").lower())
        if e:
            out.append(e)

    for cat, label, _ in CATEGORIES:
        # A rating category holding the rating down is a warning, never an alarm.
        e = reconcile(metric, curr, logged, "rating_category:" + cat, label + " Flag", label + " flag",
                      cat in curr["cats"], "warning")
        if e:
            out.append(e)
    return out


def sample(metric):
    f = metric.fields
    cats = f.get("lowest_rating_category", "")
    return {
        "up": f.get("link_status") == True,
        "flaps": f.get("link_down_counter"),
        "regs": {r: f.get(r) for r in REGISTERS},
        "cats": [c for c in cats.split(",") if c] if type(cats) == "string" else [],
    }


def severity(s, c):
    reg = s["regs"].get(c[3])
    if reg == None:
        return None
    if (reg >> c[4]) & 1:
        return "Alarm"
    if (reg >> c[5]) & 1:
        return "Warning"
    return None


def reconcile(metric, curr, logged, key, label, what, active, level):
    """A set when the condition is on and its last logged event wasn't one, a
    clear when it is off after a set, so the log alternates cleanly whatever it
    missed in between. level is the flag's severity ("alarm" or "warning")."""
    last = logged.get(key)
    if active and last != "flag_set":
        logged[key] = "flag_set"
        return event(metric, curr, "flag_set", key, label, 0, 1, what + " asserted", level)
    if not active and last == "flag_set":
        logged[key] = "flag_clear"
        return event(metric, curr, "flag_clear", key, label, 1, 0, what + " deasserted", level)
    return None


def event(metric, curr, event_type, key, label, prev_value, value, description, level=""):
    e = Metric("credo_telemetryevent")
    for k in LINK:
        if k in metric.tags:
            e.tags[k] = metric.tags[k]
    e.fields["event"] = label
    e.fields["event_type"] = event_type
    e.fields["metric"] = key
    e.fields["value_prev"] = str(prev_value)
    e.fields["value_current"] = str(value)
    e.fields["description"] = description
    e.fields["flags"] = ", ".join(chips(curr))
    # For the dashboard's colors: the changed flag's severity, and the worst of
    # those on now ("alarm" over "warning", "" with none).
    e.fields["severity"] = level
    e.fields["flags_level"] = flags_level(curr)
    # The detection time is both the value (to filter and sort on) and a label,
    # which keeps a repeat of the same event from merging into the first.
    when = time.from_timestamp(metric.time // 1000000000, metric.time % 1000000000)
    e.fields["detected_at"] = when.format("2006-01-02T15:04:05.000Z07:00")
    e.fields["time"] = metric.time // 1000000
    e.time = metric.time
    return e


def flags_level(s):
    """The worst severity among the flags on at this sample."""
    levels = [severity(s, c) for c in CONDITIONS]
    if "Alarm" in levels:
        return "alarm"
    if "Warning" in levels or s["cats"]:
        return "warning"
    return ""


def chips(s):
    """The flags on the link at this sample, by their chip labels."""
    out = [c[6] for c in CONDITIONS if severity(s, c) != None]
    return out + [chip for cat, _, chip in CATEGORIES if cat in s["cats"]]
