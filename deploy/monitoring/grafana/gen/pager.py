"""Server-side pages for a table (the Event Logs pages and Link Finder): a Per
Page select, the count found, and page buttons, seven numbers at a time.
Prometheus returns only the page asked for, so a long list never comes to the
browser whole.

A page is the rows ranked by their value (newest first for the event logs):
the top page * per_page, less those on earlier pages. The
value has to be the sort key, since PromQL ranks by nothing else.
"""

from canvas import Canvas, canvas_panel
from common import BLUE, CARD, TEXT, link, target, text_panel

PER_PAGE = (25, 50, 100, 250)


def pager_vars(count, default, options=PER_PAGE):
    """Per Page; the page, hidden and set by the buttons; and the rows' total,
    hidden, which the page buttons and the last page's size come from."""
    opts = tuple(options) if options else PER_PAGE
    default = default if default in opts else opts[0]
    return [
        {"name": "per_page", "label": "Per Page", "type": "custom", "hide": 0, "multi": False, "includeAll": False,
         "query": ",".join(str(n) for n in opts), "current": {"text": str(default), "value": str(default)},
         "options": [{"text": str(n), "value": str(n), "selected": n == default} for n in opts]},
        {"name": "page", "label": "Page", "type": "textbox", "hide": 2, "query": "1",
         "current": {"text": "1", "value": "1"}, "options": [{"text": "1", "value": "1", "selected": True}]},
        {"name": "total", "label": "Total", "type": "query", "hide": 2, "datasource": {"type": "prometheus", "uid": "prometheus"},
         "definition": f"query_result(count({count}) or vector(0))",
         "query": {"query": f"query_result(count({count}) or vector(0))", "refId": "total"},
         # query_result reads "{} 480 1793744987998": the count, then the time.
         # The time is matched as [0-9.]+, not [0-9]+: Prometheus returns it as a
         # float ("{} 480 1793744987.998") and Grafana passes that through, so an
         # all-digit pattern silently failed to match. $total then interpolated
         # empty and every pager target became invalid PromQL -- "vector( /
         # $per_page)" -- which is the "unexpected <op:/>" parse error the page
         # showed instead of its navigation.
         "regex": "/ ([0-9]+) [0-9.]+$/", "refresh": 2, "sort": 0, "multi": False, "includeAll": False},
    ]


PAGES = "scalar(clamp_min(ceil(vector($total / $per_page)), 1))"
# The page shown, as asked for. Past the last (a narrower filter can leave
# fewer pages than the buttons were last on) it is empty, and the buttons
# offer the pages there are.
PAGE = "$page"


def page_of(expr, newest_first=True):
    """The current page of expr's series, ranked by value: those up to the end
    of the page, less those up to its start. It doesn't read $total, so the
    rows show even when that variable came back empty (a Grafana load while
    Prometheus was starting), which auto-refresh, not re-running variables,
    never fixed."""
    top = "topk" if newest_first else "bottomk"
    return f"({top}($page * $per_page, {expr}) unless {top}(($page - 1) * $per_page, {expr}))"


def pager(x, y, w, uid, variables, noun):
    """The page footer: the count found and the page buttons. A button
    opens the dashboard on that page with every filter as it is.

    Returns (panels, extra_vars): extra_vars are hidden variables the caller
    must add to the dashboard's own variables (as for pager_vars' own), since
    the found line reads them by name.
    """
    def hidden(name, expr):
        return {"name": name, "label": name, "type": "query", "hide": 2, "datasource": {"type": "prometheus", "uid": "prometheus"},
                "definition": f"query_result({expr})", "query": {"query": f"query_result({expr})", "refId": name},
                # [0-9.]+ for the time, as in pager_vars' $total: Prometheus
                # returns it as a float, which [0-9]+ silently failed to match.
                "regex": "/ ([0-9]+) [0-9.]+$/", "refresh": 2, "sort": 0, "multi": False, "includeAll": False}

    last = f"vector({PAGES})"
    buttons = [("first", "«", "vector(1)", f"vector({PAGE}) > 1"),
               ("prev", "‹", f"vector({PAGE} - 1)", f"vector({PAGE}) > 1")]
    for d in range(-3, 4):
        # Seven numbers, centred on the page shown
        # (the middle one, so it can take the highlight); those past either end
        # drop out.
        buttons.append((f"p{d + 3}", None, f"vector({PAGE} + {d})", f"vector({PAGE} + {d}) >= 1 <= {PAGES}"))
    buttons += [("next", "›", f"vector({PAGE} + 1)", f"vector({PAGE}) < {PAGES}"),
                ("last", "»", last, f"vector({PAGE}) < {PAGES}")]

    extra_vars = [
        hidden("start", f"vector(({PAGE} - 1) * $per_page + 1) and on() (vector($total) > 0)"),
        hidden("end", f"clamp_max(vector({PAGE} * $per_page), $total) and on() (vector($total) > 0)"),
        # The page each button opens, one variable apiece. A canvas element's
        # link interpolates a dashboard variable, but not the ${__value.raw} of
        # its own field the way a Stat panel's does -- that left every button
        # sending the same unresolved text as var-page, which broke the page
        # shown, the buttons and the count at once. Out of range it falls back
        # to the page already shown, so a blank square is a no-op.
        *(hidden(f"go_{ref}", f"({value} and on() ({show})) or vector({PAGE})")
          for ref, _, value, show in buttons),
    ]
    # One line ("12959 events found · 1–100"): a Stat panel
    # can't join several values into one string, so this reads $total (from
    # pager_vars) and the two hidden vars above instead of querying directly.
    # HTML, not markdown, for the flex div: middle-aligned to match the
    # buttons, which a markdown panel's content (always top-aligned) can't do.
    found = text_panel(
        f'<div style="height:100%;display:flex;align-items:center;">${{total}} {noun} found · ${{start}}–${{end}}</div>',
        x, y, 8, 2, html=True)
    keep = "&".join(f"${{{v}:queryparam}}" for v in variables)
    # legend names each series so canvas.rect's field= (matched by name, not
    # refId) finds it; its text="" fallback is what leaves a filtered-out
    # (out-of-range) button's square blank instead of showing stale data.
    targets = [target(ref, f"{value} and on() ({show})", legend=ref) for ref, _, value, show in buttons]
    overrides = [{"matcher": {"id": "byFrameRefID", "options": ref},
                  "properties": [{"id": "mappings", "value": [{"type": "range", "options": {"from": 0, "to": 1e9, "result": {"text": text, "index": 0}}}]}]}
                 for ref, text, _, _ in buttons if text]
    # Fixed small squares: a Canvas, not a Stat
    # panel, because a Stat panel stretches its value tiles to fill the row
    # between however many of them currently have data, so with few pages a
    # lone button (no neighbors to share the width with) blows up to fill it.
    # A missing field just leaves its square blank (canvas.rect's fallback),
    # same as every other cell drawn from maybe-absent data in this codebase.
    # The panel is the same height as found (row alignment, and the scrollbar
    # found got at a shorter height), but the design space is taller than the
    # squares themselves, so they stay small instead of stretching to fill it.
    sq, gap, box_h = 16, 3, 56
    design_w = len(buttons) * sq + (len(buttons) - 1) * gap
    c = Canvas(design_w, box_h)
    for i, (ref, _, _, _) in enumerate(buttons):
        url = f"/d/{uid}/?{keep}&var-page=${{go_{ref}}}&${{__url_time_range}}"
        c.rect(i * (sq + gap), (box_h - sq) / 2, sq, sq, field=ref, text="", color=TEXT, size=10,
              bg=BLUE if ref == "p3" else CARD, radius=3, links=[link("Go to page", url)])
    panel_w = w - 16
    buttons_panel = canvas_panel("", x + 8, y, panel_w, 2, c, targets, overrides=overrides)
    return [found, buttons_panel], extra_vars
