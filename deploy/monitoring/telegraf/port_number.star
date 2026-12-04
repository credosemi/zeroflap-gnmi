# Derive the 1-based front-panel port number from zf-gnmi's `port_id` path
# key (the 0-based cage index), and expose it as the `port` tag.
#
# Why not parse the interface name: it only works where the name's number is
# the port number. It is on Cumulus (swp1..swp64) and on EOS (Ethernet1..64),
# but NOT on SONiC, whose names count lanes -- Ethernet0, Ethernet8, ...,
# Ethernet504 for the same 64 cages. Parsing those yields ports 0..504, so the
# Datacenter grid (1..64) placed only the nine that happened to land in range
# and left the rest of the switch blank.
#
# `port_id` is a path key zf-gnmi serves on every interface and is the same
# 0-based cage index on every platform, so +1 is correct everywhere. It is a
# no-op for Cumulus and EOS, which already resolved to the same numbers.

def apply(metric):
    port_id = metric.tags.get("port_id")
    if port_id == None:
        return metric
    n = int(port_id)
    if n < 0:
        return metric
    metric.tags["port"] = str(n + 1)
    return metric
