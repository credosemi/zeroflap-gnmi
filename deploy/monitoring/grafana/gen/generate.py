#!/usr/bin/env python3
"""Generate the dashboards: System Overview, Datacenter, Event Logs, Link
Finder, Link Level Metrics and Switch Level Metrics in the main folder itself,
numbered to list in that order; Switch View and Port (Media, Host) in the .
folder, unnumbered and out of that list on purpose.

The port grids and the cable diagram are Canvas panels with hundreds of
positioned elements, which is why the JSON is generated rather than written by
hand.

    python deploy/monitoring/grafana/gen/generate.py [page ...]

writes every page, or only the named modules' (generate.py telemetry port);
running a page's module on its own writes just that one. Commit the JSON and
regenerate after changing the scripts; don't edit the JSON directly.

The dashboards read the credo:dc:* and credo:dc_band:* recording rules in
prometheus/rules.yml.

One module per page, each with a PAGES list of (directory, filename, builder),
and the helpers they share: common.py (output folders, UIDs and links between
pages, palette, panels, variables, write), canvas.py, charts.py (time series and
their headers), metrics.py (the Metric dropdown), flags.py (flag chips),
pager.py (server-side pages) and eventlog.py. A new page is a module of its own
with a PAGES list, added to MODULES below.
"""

import sys

import analytics
import datacenter
import device_events
import home
import linkfinder
import port
import system
from common import write

MODULES = [system, home, datacenter, port, device_events, linkfinder, analytics]


def main(names):
    known = {m.__name__: m for m in MODULES}
    unknown = [n for n in names if n not in known]
    if unknown:
        sys.exit(f"unknown page {', '.join(unknown)}; one of {', '.join(known)}")
    for m in [known[n] for n in names] or MODULES:
        write(m.PAGES)


if __name__ == "__main__":
    main(sys.argv[1:])
