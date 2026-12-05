"""Canvas panels: hundreds of positioned elements (the port grids, the cable
diagram, the Status card, the System Overview diagram)."""

from common import BAND, LINE, TEXT, panel


class Canvas:
    """Canvas elements laid out in a fixed design space (w x h).

    Placement is stored as percentages (the "scale" constraint), so the drawing
    stretches with its panel; text sizes stay in px. Every element is a
    rectangle: unlike metric-value, it falls back to its fixed text and color
    when its field is missing (a port with no data shows "-" on gray).

    Canvas gives every element a 10px minimum size, so thin lines are drawn as
    connections between elements instead (connect).
    """

    def __init__(self, w, h):
        self.w, self.h, self.elements = w, h, []

    def rect(self, x, y, w, h, *, text="", field=None, size=12, color=TEXT, color_field=None, align="center", valign="middle",
             bg=None, bg_field=None, border=None, border_field=None, border_width=0, radius=0, rotation=0, links=()):
        """Add a rectangle; returns its index for connect."""
        txt = {"mode": "field", "field": field, "fixed": text} if field else {"mode": "fixed", "fixed": text}
        placement = {"left": _pct(x, self.w), "right": _pct(self.w - x - w, self.w), "top": _pct(y, self.h), "bottom": _pct(self.h - y - h, self.h)}
        if rotation:
            placement["rotation"] = rotation
        el = {
            "type": "rectangle",
            "name": f"e{len(self.elements)}",
            "config": {"text": txt, "color": _color(color, color_field), "size": size, "align": align, "valign": valign},
            "constraint": {"horizontal": "scale", "vertical": "scale"},
            "placement": placement,
            "background": {"color": _color(bg or "transparent", bg_field)},
            "border": {"color": _color(border or "transparent", border_field), "width": border_width, "radius": radius},
        }
        if links:
            el["links"] = list(links)
        self.elements.append(el)
        return len(self.elements) - 1

    def connect(self, src, src_y, dst, dst_y, *, color=LINE, color_field=None, width=2, direction="none",
                src_x=1, dst_x=-1):
        """A straight line from the right edge of element src to the left edge of dst.

        y is relative to each element's center: 1 is its top edge, -1 its bottom.
        x is the same across: 1 the right edge, -1 the left, 0 the middle, so
        src_x=0, src_y=-1 to dst_x=0, dst_y=1 drops from one element's bottom
        edge to another's top.
        direction "forward" draws an arrowhead at dst.
        """
        self.elements[src].setdefault("connections", []).append({
            "source": {"x": src_x, "y": src_y},
            "target": {"x": dst_x, "y": dst_y},
            "targetName": self.elements[dst]["name"],
            "path": "straight",
            "color": _color(color, color_field),
            "size": {"fixed": width, "min": 1, "max": 10},
            "direction": {"fixed": direction},
        })

    def options(self):
        return {
            "inlineEditing": False, "panZoom": False, "zoomToContent": False, "infinitePan": False, "showAdvancedTypes": True,
            "tooltip": {"mode": "none", "disableForOneClick": True},
            "root": {
                "type": "frame", "name": "Element root", "elements": self.elements,
                "background": {"color": {"fixed": "transparent"}}, "border": {"color": {"fixed": "transparent"}},
                "constraint": {"horizontal": "left", "vertical": "top"}, "placement": {"left": 0, "top": 0, "width": 100, "height": 100},
            },
        }


def _color(fixed, field=None):
    return {"fixed": fixed, "field": field} if field else {"fixed": fixed}


def _pct(v, total):
    return round(100 * v / total, 3)


def canvas_panel(title, x, y, w, h, c, targets, defaults=None, overrides=(), **extra):
    return panel(
        "canvas", title, x, y, w, h, targets,
        fieldConfig={"defaults": {"mappings": [], "color": {"mode": "thresholds"}, "thresholds": BAND, **(defaults or {})}, "overrides": list(overrides)},
        options=c.options(), **extra,
    )
