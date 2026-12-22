#!/usr/bin/env python3
"""Draw the pictures in this repository's README.

    python3 docs/assets/generate.py --fonts DIR [picture ...]

Each picture is written next to this file as <name>-dark.svg and
<name>-light.svg. DIR holds Inter-400, -500, -600 and JetBrainsMono-400, -500
as .woff2 files (both fonts are under the SIL Open Font License). Needs the
packages fonttools, brotli and uharfbuzz.

GitHub shows SVGs as images, which cannot load fonts, so text is drawn as
outlines. One unit is about one pixel in the README's column. Colours carry
meaning: cyan is the agent's side, orange is ARTEX's side or a warning.
"""
import argparse
import pathlib
from xml.sax.saxutils import escape

import uharfbuzz as hb
from fontTools.pens.svgPathPen import SVGPathPen
from fontTools.ttLib import TTFont

DARK = dict(
    name="dark", bg="#070a11", bg2="#0a0e17", card="#0e141f", card2="#151c29", well="#070a11",
    line="#232d3e", rule="#1b2432", text="#f3f6fb", muted="#a7b0bf", faint="#7d889b", dot="#364155",
    accent="#14bdf2", accent_text="#3ccbf6", signal="#ff8b3e", signal_text="#ff9a57", row="#131d47",
    navy="#17226a", glow=.95, halo=.42, grid=.5, chip="#080c14", on_accent="#04121a", bar2="#17506a",
    shadow="#000000", shade=.45,
)
LIGHT = dict(
    name="light", bg="#f1f5fb", bg2="#e9f0f9", card="#ffffff", card2="#fbfdff", well="#f3f7fc",
    line="#d3dce8", rule="#e3e9f2", text="#0a1020", muted="#475266", faint="#66738a", dot="#c3cedc",
    accent="#12b4e8", accent_text="#056f98", signal="#f0762a", signal_text="#b04a0c", row="#d8f1fc",
    navy="#9fd4f5", glow=.8, halo=.34, grid=.55, chip="#ffffff", on_accent="#04121a", bar2="#a9dcf0",
    shadow="#1b3a5c", shade=.10,
)
MOTION_OFF = "@media(prefers-reduced-motion:reduce){*{animation:none!important}.flow{display:none}}"


def num(v):
    s = f"{v:.2f}".rstrip("0").rstrip(".")
    return "0" if s in ("", "-0") else s


class Face:
    """One font file: shapes a line and hands out glyph outlines."""

    def __init__(self, path, key):
        self.key, self.tt, axes = key, TTFont(path), {}
        if "fvar" in self.tt:  # some builds ship one variable file under every weight's name
            axes = {"wght": int(key[1:])}
        self.glyphs = self.tt.getGlyphSet(location=axes)
        self.order, self.upm = self.tt.getGlyphOrder(), self.tt["head"].unitsPerEm
        self.tt.flavor = None
        plain = pathlib.Path(path).with_suffix(".ttf")
        if not plain.exists():
            self.tt.save(plain)
        self.hb = hb.Font(hb.Face(hb.Blob.from_file_path(str(plain))))
        self.hb.set_variations(axes)

    def shape(self, text):
        buf = hb.Buffer()
        buf.add_str(text)
        buf.guess_segment_properties()
        hb.shape(self.hb, buf, {"kern": True, "liga": False, "calt": False})
        if any(i.codepoint == 0 for i in buf.glyph_infos):
            raise SystemExit(f"{self.key} has no glyph for something in {text!r}")
        return [(i.codepoint, p.x_advance) for i, p in zip(buf.glyph_infos, buf.glyph_positions)]

    def outline(self, gid):
        pen = SVGPathPen(self.glyphs, ntos=lambda v: str(round(v)))
        self.glyphs[self.order[gid]].draw(pen)
        return pen.getCommands()


class Art:
    """One picture in one theme. Drawing methods append in painting order."""

    def __init__(self, faces, theme, w, h, title, desc):
        self.faces, self.c, self.w, self.h, self.title, self.desc = faces, theme, w, h, title, desc
        self.body, self.used, self.defs, self.css = [], {}, [], ""

    def add(self, s):
        self.body.append(s)

    def colour(self, name):
        return self.c.get(name, name)

    # text ------------------------------------------------------------------
    def width(self, s, size, font="i400", track=0):
        f = self.faces[font]
        return sum(a + track * f.upm for _, a in f.shape(s)) * size / f.upm - track * size

    def text(self, x, y, s, size=14, font="i400", fill="text", anchor="start", track=0, op=None):
        """Draw s with its baseline at y; returns the x where it ends."""
        f, w = self.faces[font], self.width(s, size, font, track)
        x -= {"start": 0, "middle": w / 2, "end": w}[anchor]
        pen, uses = 0, []
        for gid, adv in f.shape(s):
            d = self.used.get((font, gid))
            if d is None:
                d = self.used[(font, gid)] = f.outline(gid)
            if d:
                uses.append(f'<use href="#{font}-{gid}" x="{num(pen)}"/>')
            pen += adv + track * f.upm
        k = size / f.upm
        o = f' opacity="{op}"' if op else ""
        self.add(f'<g fill="{self.colour(fill)}" transform="translate({num(x)} {num(y)}) scale({k:.5f} {-k:.5f})"{o}>{"".join(uses)}</g>')
        return x + w

    def mono(self, x, y, s, size=12.5, fill="muted", anchor="start", bold=False):
        return self.text(x, y, s, size, "m500" if bold else "m400", fill, anchor)

    def head(self, x, y, s, size, anchor="start", fill="text"):
        return self.text(x, y, s, size, "i600", fill, anchor, track=-.032 if size > 24 else -.018)

    # shapes ----------------------------------------------------------------
    def rect(self, x, y, w, h, r=0, fill="none", stroke=None, sw=1, op=None, extra=""):
        s = f' stroke="{self.colour(stroke)}" stroke-width="{sw}"' if stroke else ""
        o = f' opacity="{op}"' if op else ""
        self.add(f'<rect x="{num(x)}" y="{num(y)}" width="{num(w)}" height="{num(h)}" rx="{r}" fill="{self.colour(fill)}"{s}{o}{extra}/>')

    def path(self, d, stroke="line", sw=1, dash=None, fill="none", op=None, extra=""):
        k = f' stroke-dasharray="{dash}"' if dash else ""
        o = f' opacity="{op}"' if op else ""
        self.add(f'<path d="{d}" fill="{self.colour(fill)}" stroke="{self.colour(stroke)}" stroke-width="{sw}" stroke-linecap="round" stroke-linejoin="round"{k}{o}{extra}/>')

    def hline(self, x0, x1, y, stroke="rule"):
        self.rect(x0, y, x1 - x0, 1, fill=stroke)

    def dot(self, x, y, r=3.5, fill="accent", extra=""):
        self.add(f'<circle cx="{num(x)}" cy="{num(y)}" r="{r}" fill="{self.colour(fill)}"{extra}/>')

    def tick(self, x, y, fill="accent_text", k=1.0):
        self.path(f"M{num(x)} {num(y - 4 * k)}l{num(3.2 * k)} {num(3.4 * k)}l{num(6 * k)} {num(-7 * k)}", fill, 1.6)

    def glow(self, cx, cy, rx, ry, stops, op=1.0):
        i = f"g{len(self.defs)}"
        s = "".join(f'<stop offset="{o}" stop-color="{self.colour(c)}" stop-opacity="{a}"/>' for o, c, a in stops)
        self.defs.append(f'<radialGradient id="{i}">{s}</radialGradient>')
        self.add(f'<ellipse cx="{num(cx)}" cy="{num(cy)}" rx="{num(rx)}" ry="{num(ry)}" fill="url(#{i})" opacity="{num(op)}"/>')

    # surface ---------------------------------------------------------------
    def surface(self, lamp=None, rails=True):
        """The ground: a lamp above the top edge and two dashed rails."""
        w, h = self.w, self.h
        self.rect(0, 0, w, h, fill="url(#ground)")
        if lamp:
            cx, ry, reach = lamp
            self.glow(cx, 0, w * .66, ry * 1.75, [(0, "navy", .95), (.45, "navy", .5), (1, "navy", 0)], reach)
            self.glow(cx, -ry * .12, w * .47, ry, [(0, "accent", 1), (.34, "accent", .78), (.66, "accent", .24), (1, "accent", 0)], self.c["glow"] * reach)
        if rails:
            for x in (22, w - 22):
                self.path(f"M{x} 0V{h}", "line", 1, "3 5")

    def halo(self, x, y, w, h, op=1.0):
        """Light behind a window, with a dot grid that fades out."""
        cx, cy = x + w / 2, y + h / 2
        self.glow(cx, cy, w * .78, h * .82, [(0, "accent", .9), (.5, "accent", .55), (.78, "accent", .14), (1, "accent", 0)], self.c["halo"] * op)
        i = f"m{len(self.defs)}"
        self.defs.append(f'<radialGradient id="{i}f"><stop offset=".45" stop-color="#fff"/><stop offset="1" stop-color="#fff" stop-opacity="0"/></radialGradient>'
                         f'<mask id="{i}"><ellipse cx="{num(cx)}" cy="{num(cy)}" rx="{num(w * .85)}" ry="{num(h * .85)}" fill="url(#{i}f)"/></mask>')
        self.rect(x - w * .4, y - h * .4, w * 1.8, h * 1.8, fill="url(#grid)", op=num(self.c["grid"] * op), extra=f' mask="url(#{i})"')

    def window(self, x, y, w, h, title, badge=None, lit=True, live=False):
        """A window with a title bar; returns the y below the bar."""
        for i in range(6):
            self.rect(x - i, y + 3 + i * 2, w + 2 * i, h, 12 + i, fill="shadow", op=num(self.c["shade"] / 6))
        self.rect(x, y, w, h, 11, fill="url(#card)")
        self.rect(x + .5, y + .5, w - 1, h - 1, 10.5, stroke="url(#edge)" if lit else "line")
        for i in range(3):
            self.dot(x + 17 + i * 11, y + 19, 3, "dot")
        tx = x + 53
        if live:
            self.dot(tx + 3, y + 19, 3.5, "accent", ' class="live"')
            tx += 13
        self.mono(tx, y + 23.3, title)
        if badge:
            self.chip(x + w - 9 - self.width(badge, 11.5, "m400") - 16, y + 8, badge, size=11.5, h=22)
        self.hline(x + 1, x + w - 1, y + 38)
        return y + 39

    def chip(self, x, y, s, size=12, h=24, fill="muted", mark=None, solid=False, bold=False):
        """A small label; returns the x where it ends."""
        w = self.width(s, size, "m500" if bold or solid else "m400") + 16 + (13 if mark else 0)
        self.rect(x + .5, y + .5, w - 1, h - 1, 4, fill="accent" if solid else "chip", stroke=None if solid else "line")
        tx = x + 8
        if mark:
            self.rect(tx, y + h / 2 - 3.5, 7, 7, 1, fill=mark)
            tx += 13
        self.mono(tx, y + h / 2 + size * .36, s, size, "on_accent" if solid else fill, bold=bold or solid)
        return x + w

    def code(self, x, y, w, rows, hot=None, size=12, lead=24):
        """Numbered lines; each row is a list of (text, colour)."""
        h = lead * len(rows) + 14
        self.rect(x + .5, y + .5, w - 1, h - 1, 6, fill="well", stroke="line")
        for i, row in enumerate(rows):
            top = y + 7 + i * lead
            if i == hot:
                self.rect(x + 1, top, w - 2, lead, fill="row")
                self.rect(x + 1, top, 2, lead, fill="signal")
            self.mono(x + 13, top + lead / 2 + size * .36, str(i + 1), size, "faint")
            cx = x + 33
            for s, c in row:
                cx = self.mono(cx, top + lead / 2 + size * .36, s, size, c) + self.width("0", size, "m400")
        return y + h

    def arrow(self, d, fill="faint", flow=None, dash="3 5"):
        """A dashed connector with a head at its end; flow sends light along it."""
        self.path(d, fill, 1.3, dash)
        if flow:
            self.path(d, flow, 2.4, extra=f' pathLength="100" class="flow {"back" if flow == "accent" else ""}"')

    def tip(self, x, y, way, fill="faint"):
        dx, dy = {"r": (1, 0), "l": (-1, 0), "d": (0, 1), "u": (0, -1)}[way]
        a = 4.5
        self.path(f"M{num(x - a * dx - a * dy)} {num(y - a * dy - a * dx)}L{num(x)} {num(y)}L{num(x - a * dx + a * dy)} {num(y - a * dy + a * dx)}", fill, 1.5)

    def svg(self):
        c = self.c
        glyphs = "".join(f'<path id="{f}-{g}" d="{d}"/>' for (f, g), d in self.used.items() if d)
        css = self.css + "@keyframes live{50%{opacity:.35}}.live{animation:live 2.4s ease-in-out infinite}" + MOTION_OFF
        fixed = (f'<linearGradient id="ground" x1="0" y1="0" x2="0" y2="1"><stop offset="0" stop-color="{c["bg"]}"/><stop offset="1" stop-color="{c["bg2"]}"/></linearGradient>'
                 f'<linearGradient id="card" x1="0" y1="0" x2="0" y2="1"><stop offset="0" stop-color="{c["card2"]}"/><stop offset=".5" stop-color="{c["card"]}"/></linearGradient>'
                 f'<linearGradient id="edge" x1="0" y1="0" x2="1" y2=".7"><stop offset="0" stop-color="{c["accent"]}"/><stop offset=".45" stop-color="{c["line"]}"/></linearGradient>'
                 f'<pattern id="grid" width="8" height="8" patternUnits="userSpaceOnUse"><circle cx="1" cy="1" r=".8" fill="{c["accent"]}" fill-opacity=".55"/></pattern>'
                 f'<clipPath id="frame"><rect width="{self.w}" height="{self.h}" rx="14"/></clipPath>')
        return (f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {self.w} {self.h}" width="{self.w}" height="{self.h}" role="img" aria-labelledby="t d">\n'
                f'<title id="t">{escape(self.title)}</title>\n<desc id="d">{escape(self.desc)}</desc>\n<style>{css}</style>\n'
                f'<defs>{fixed}{"".join(self.defs)}{glyphs}</defs>\n<g clip-path="url(#frame)">\n' + "\n".join(self.body)
                + f'\n</g>\n<rect x=".5" y=".5" width="{self.w - 1}" height="{self.h - 1}" rx="13.5" fill="none" stroke="{c["line"]}"/>\n</svg>\n')


FLOW = ("@keyframes flow{0%{stroke-dashoffset:0;opacity:0}8%,60%{opacity:1}70%,to{stroke-dashoffset:-100;opacity:0}}"
        ".flow{stroke-dasharray:9 200;animation:flow 3.6s linear infinite}.back{animation-delay:1.8s}")


def mark(a, x, y, k=1.0):
    """The sign: two halves that meet, ARTEX's and the agent's."""
    a.path(f"M{num(x + 8 * k)} {num(y)}H{num(x + 5 * k)}a{num(5 * k)} {num(5 * k)} 0 0 0 {num(-5 * k)} {num(5 * k)}v{num(8 * k)}a{num(5 * k)} {num(5 * k)} 0 0 0 {num(5 * k)} {num(5 * k)}h{num(3 * k)}", "signal", 2.6 * k)
    a.path(f"M{num(x + 14 * k)} {num(y)}h{num(3 * k)}a{num(5 * k)} {num(5 * k)} 0 0 1 {num(5 * k)} {num(5 * k)}v{num(8 * k)}a{num(5 * k)} {num(5 * k)} 0 0 1 {num(-5 * k)} {num(5 * k)}h{num(-3 * k)}", "accent", 2.6 * k)
    a.path(f"M{num(x + 6.5 * k)} {num(y + 9 * k)}h{num(9 * k)}", "text", 2.6 * k)


def hero(faces, theme):
    a = Art(faces, theme, 880, 500, "artex-mcp", "ARTEX makes the calls, your agent picks up. Two windows from a real run: Claude Code claims the planner's turn and answers with prove_goal, after which ARTEX marks goal 273 as met; artex_review then reports six checks passed and one warning.")
    a.surface((440, 150, 1))
    a.rect(40.5, 24.5, 799, 47, 9, fill="bg", stroke="line", op=".94")
    mark(a, 58, 39)
    a.text(92, 54, "artex-mcp", 17, "i600", track=-.02)
    x = a.mono(822, 53, "model port :8790", anchor="end")
    a.mono(822 - a.width("model port :8790", 12.5, "m400") - 24, 53, "MCP port :8795", anchor="end")
    # words
    a.add(f'<path d="M45 151l4.5-4.5 4.5 4.5-4.5 4.5z" fill="{a.colour("accent")}"/>')
    a.mono(64, 155.3, "MCP server for ARTEX", 13)
    for i, s in enumerate(("ARTEX makes", "the calls. Your", "agent picks up.")):
        a.head(43, 209 + i * 51, s, 47)
    for i, s in enumerate(("Your coding agent drives the pentest,", "thinks for it, and checks what it did.")):
        a.text(45, 352 + i * 25, s, 17, "i400", "muted")
    x = 45
    for s in ("Claude Code", "Codex", "Hermes"):
        x = a.chip(x, 402, s, 12.5, 30, "text", bold=True) + 8
    a.tick(45, 462)
    a.mono(62, 462, "ARTEX still runs every tool call itself", 12.5)
    # a real turn
    X, Y, W = 462, 122, 348
    a.halo(X + 24, Y + 20, W, 300)
    a.window(X + 74, Y + 216, 304, 124, "artex_review", "task 58")
    for i, (s, v, c) in enumerate((("Goals proven", "pass", "accent"), ("Facts backed", "warn", "signal"))):
        y = Y + 281 + i * 32
        a.dot(X + 94, y - 4.5, 3.5, c)
        a.text(X + 108, y, s, 13.5, "i400", "muted")
        a.mono(X + 360, y, v, 12.5, c + "_text", "end")
        if i == 0:
            a.hline(X + 90, X + 362, y + 11)
    y = a.window(X, Y, W, 224, "exp58-planner", "turn 4 of 5", live=True)
    x = a.chip(X + 18, y + 14, "ARTEX asks", mark="signal", fill="text", bold=True)
    a.chip(x + 7, y + 14, "planner")
    a.code(X + 18, y + 50, W - 36, [[("brain_claim", "text"), ("exp58-planner", "muted")], [("brain_reply", "text"), ("prove_goal", "muted")], [("goal 273", "signal_text"), ("marked met", "text")]], hot=2)
    a.text(X + 18, Y + 206, "Claude Code answered. ARTEX ran the call.", 13, "i400", "muted")
    return a


def jobs(faces, theme):
    a = Art(faces, theme, 880, 420, "Three jobs", "One: drive it, with artex_task_create. Two: be its brain; in the recorded run the agent answered two goals turns, five planner turns and three worker turns. Three: review its work; artex_review passed six checks and warned on one.")
    a.surface((440, 70, .55), rails=False)
    cols = [(24, "01", "Drive it", ("Create a task, steer it,", "talk to its main agent.")), (308, "02", "Be its brain", ("Answer the model calls of", "every role, or of some.")), (592, "03", "Review its work", ("Read the evidence and a", "computed audit of the run."))]
    W = 264
    for i, (x, n, t, sub) in enumerate(cols):
        if i < 2:
            a.path(f"M{x + 48} 44H{x + 274}", "accent" if i == 0 else "faint", 1.3, "3 5", op=".7")
        a.rect(x + .5, 28.5, 31, 31, 6, fill="chip", stroke="accent" if i == 0 else "line")
        a.mono(x + 16, 48.5, n, 12.5, "accent_text", "middle", bold=True)
        a.head(x, 92, t, 20)
        for k, s in enumerate(sub):
            a.text(x, 114 + k * 19, s, 13.5, "i400", "muted")
    a.halo(cols[1][0], 160, W, 210, .8)
    top, H = 156, 240
    # drive
    x = 24
    a.window(x, top, W, H, "artex_task_create", lit=True)
    a.mono(x + 18, top + 64, "goal", 12, "faint")
    a.text(x + 66, top + 64, "Home page is served", 13, "i500")
    a.text(x + 66, top + 82, "to anonymous users", 13, "i500")
    a.mono(x + 18, top + 109, "brain", 12, "faint")
    a.mono(x + 66, top + 109, "self", 12.5, "accent_text", bold=True)
    a.hline(x + 18, x + W - 18, top + 126)
    a.mono(x + 18, top + 150, "artex_control", 12, "faint")
    cx = x + 18
    for s in ("pause", "resume", "extend"):
        cx = a.chip(cx, top + 162, s) + 6
    a.chip(x + 18, top + 200, "task 58 created", solid=True, h=25)
    # brain
    x = 308
    a.window(x, top, W, H, "turns answered", "10", live=True)
    for i, (s, n) in enumerate((("goals", 2), ("planner", 5), ("worker", 3), ("main", 0))):
        y = top + 68 + i * 31
        a.mono(x + 18, y, s, 12.5, "text" if n else "faint")
        a.rect(x + 86, y - 8, 134, 7, 3.5, fill="rule")
        if n:
            a.rect(x + 86, y - 8, 134 * n / 5, 7, 3.5, fill="accent")
        a.mono(x + W - 18, y, str(n), 12.5, "text" if n else "faint", "end")
    a.hline(x + 18, x + W - 18, top + 184)
    a.text(x + 18, top + 208, "Turns no agent takes can go", 12.5, "i400", "muted")
    a.text(x + 18, top + 225, "to one upstream provider.", 12.5, "i400", "muted")
    # review
    x = 592
    a.window(x, top, W, H, "artex_review", "task 58")
    for i, (s, v) in enumerate((("Facts backed", 0), ("Goals proven", 1), ("Intents finished", 1), ("Findings verified", 1), ("No error-heavy sessions", 1), ("No approvals waiting", 1), ("Token usage", 1))):
        y = top + 63 + i * 26.5
        a.text(x + 18, y, s, 13, "i400", "muted" if v else "text")
        if v:
            a.tick(x + W - 63, y, "accent_text", .9)
            a.mono(x + W - 18, y, "pass", 12, "muted", "end")
        else:
            a.rect(x + 1, y - 17, W - 2, 25, fill="signal", op=".12")
            a.rect(x + 1, y - 17, 2, 25, fill="signal")
            a.mono(x + W - 18, y, "warn", 12, "signal_text", "end", bold=True)
    return a


TURNS = [  # role, start and end in seconds after artex_task_create, what the turn did
    ("goals", .02, 8.24, "scope and goal"), ("goals", 8.26, 10.66, ""), ("planner", 11.58, 23.68, "find the asset"),
    ("planner", 23.71, 27.50, "send a worker"), ("planner", 27.53, 30.18, ""), ("worker", 28.35, 42.72, "read the page"),
    ("worker", 42.73, 52.05, "record two facts"), ("worker", 52.07, 55.28, ""), ("planner", 56.14, 62.27, "prove the goal"),
    ("planner", 62.28, 64.98, ""),
]


def job(faces, theme):
    a = Art(faces, theme, 880, 400, "One real job, turn by turn", "Claude Code answered ten turns in 65 seconds: two for goals, three for the planner, three for the worker, then two more for the planner. The goal was proven 62 seconds after the task was created.")
    a.surface((160, 60, .5), rails=False)
    a.halo(230, 60, 620, 280, .55)
    a.text(28, 62, "Goal proven in", 14, "i400", "muted")
    e = a.head(24, 128, "62", 76, fill="accent_text")
    a.mono(e + 9, 128, "seconds", 13)
    a.rect(28, 148, 158, 1, fill="line")
    a.rect(28, 148, 56, 1.5, fill="accent")
    for i, (n, s) in enumerate((("10", "turns answered"), ("0", "turns refused"), ("1", "agent, three roles"))):
        a.mono(28, 182 + i * 27, n, 13, "text", bold=True)
        a.text(54, 182 + i * 27, s, 13.5, "i400", "muted")
    a.rect(28, 330, 14, 9, 2, fill="accent")
    a.text(50, 339, "tool calls", 12.5, "i400", "muted")
    a.rect(28, 351, 14, 9, 2, fill="bar2")
    a.text(50, 360, "text reply", 12.5, "i400", "muted")
    x0, y0, w, h = 214, 28, 642, 344
    a.window(x0, y0, w, h, "task 58, Claude Code as the brain", "2026-12-22")
    left, right = x0 + 82, x0 + w - 24
    at = lambda t: left + t * (right - left) / 68
    top, lane = y0 + 52, 72
    for t in range(0, 61, 10):
        a.rect(at(t), top, 1, lane * 3, fill="rule")
        a.mono(at(t), top + lane * 3 + 20, f"{t}s" if t else "0", 11.5, "faint", "middle")
    lanes = ("goals", "planner", "worker")
    for i, s in enumerate(lanes):
        a.mono(x0 + 18, top + lane * i + 46, s, 12.5, "text")
        if i:
            a.hline(x0 + 18, right, top + lane * i)
    for role, s, e, label in TURNS:
        y = top + lane * lanes.index(role) + 32
        a.rect(at(s) + .5, y, at(e) - at(s) - 1.5, 20, 3, fill="accent" if label else "bar2")
        if label:
            end = label == "prove the goal"
            a.text(at(e) - 3 if end else at(s) + 1, y - 8 if label != "send a worker" else y + 35, label, 12.5, "i400", "muted", "end" if end else "start")
    a.rect(at(62.27) - .5, top - 2, 1.5, lane * 3 + 2, fill="signal")
    a.chip(at(62.27) - 91, top + 30, "goal met", fill="text", mark="signal", bold=True)
    y = y0 + h - 25
    a.hline(x0 + 1, x0 + w - 1, y - 16)
    a.mono(x0 + 18, y + 8, "1:05", 12)
    a.rect(left, y + 3, right - left, 2, 1, fill="line")
    a.css = (f"@keyframes play{{from{{transform:scaleX(0)}}85%,to{{transform:scaleX(1)}}}}.play{{transform-origin:{num(left)}px 0;animation:play 13s linear infinite}}"
             f"@keyframes head{{from{{transform:translateX({num(left - at(65))}px)}}85%,to{{transform:none}}}}.head{{animation:head 13s linear infinite}}")
    a.rect(left, y + 3, at(65) - left, 2, 1, fill="accent", extra=' class="play"')
    a.dot(at(65), y + 4, 4.5, "accent", ' class="head"')
    return a


def wiring(faces, theme):
    a = Art(faces, theme, 880, 572, "How artex-mcp is wired", "Agents connect to artex-mcp's MCP port, 8795, over HTTP on loopback, each with its own token. ARTEX sends its model calls to the model port, 8790, which is never published. Inside, a broker holds turns, leases and routes, and a turn log keeps metadata only. artex-mcp also calls ARTEX's REST API as its own user, reads ARTEX's Postgres through six read-only views, and sends turns no agent serves to one upstream provider. ARTEX is unmodified and runs every tool call itself.")
    a.css = FLOW
    a.surface((440, 110, .8))
    a.halo(302, 60, 276, 320)
    # connectors, under the windows
    a.arrow("M218 150H302", "accent", "accent")
    a.tip(301, 150, "r", "accent")
    a.arrow("M660 150H578", "signal", "signal")
    a.tip(579, 150, "l", "signal")
    a.arrow("M578 300H660")
    a.tip(659, 300, "r")
    a.arrow("M376 392V452")
    a.tip(376, 451, "d")
    a.arrow("M504 392V452")
    a.tip(504, 451, "d")
    a.mono(260, 138, "MCP", 12, "text", "middle", bold=True)
    a.mono(260, 170, "HTTP", 11.5, "faint", "middle")
    a.mono(619, 138, "calls", 12, "text", "middle", bold=True)
    a.mono(619, 288, "REST API", 12, "text", "middle", bold=True)
    a.mono(619, 320, "own user", 11.5, "faint", "middle")
    # agents
    a.window(38, 72, 180, 210, "agents", lit=False)
    for i, s in enumerate(("Claude Code", "Codex", "Hermes")):
        y = 140 + i * 36
        a.dot(60, y - 4.5, 3.5, "accent")
        a.text(74, y, s, 14.5, "i500")
        a.hline(56, 200, y + 14)
    a.text(56, 260, "One token each", 13, "i400", "muted")
    # artex-mcp
    y = a.window(302, 44, 276, 348, "artex-mcp", "one binary", live=True)
    for x, t, p, l1, l2, c in ((318, "MCP port", ":8795", "tools, prompts", "loopback only", "accent"), (446, "model port", ":8790", "OpenAI API", "never published", "signal")):
        a.rect(x + .5, y + 17.5, 115, 122, 7, fill="well", stroke="line")
        a.rect(x + 10, y + 17, 24, 2, fill=c)
        a.mono(x + 11, y + 42, t, 12)
        a.mono(x + 11, y + 66, p, 17, c + "_text", bold=True)
        a.text(x + 11, y + 97, l1, 12, "i400", "muted")
        a.text(x + 11, y + 115, l2, 12, "i400", "muted")
    a.path(f"M376 {y + 140}V{y + 162}M504 {y + 140}V{y + 162}", "faint", 1.3, "3 5")
    a.rect(318.5, y + 162.5, 243, 62, 7, fill="well", stroke="line")
    a.text(335, y + 189, "Broker", 15, "i600")
    a.text(335, y + 209, "turns, leases, routes", 12.5, "i400", "muted")
    a.rect(318.5, y + 236.5, 243, 56, 7, stroke="line", extra=' stroke-dasharray="4 4"')
    a.text(335, y + 260, "Turn log", 14, "i500")
    a.text(335, y + 279, "metadata only, never text", 12.5, "i400", "muted")
    # ARTEX
    a.window(660, 72, 182, 292, "ARTEX", ":8787", lit=False)
    for i, s in enumerate(("Goals", "Planner", "Worker", "Main agent")):
        a.dot(682, 135.500 + i * 25, 3.5, "signal")
        a.text(696, 140 + i * 25, s, 14, "i500")
    a.hline(678, 824, 234)
    a.text(678, 260, "Runs every tool call", 13, "i500")
    a.text(678, 279, "itself, with its own", 13, "i400", "muted")
    a.text(678, 297, "scope, sandbox and", 13, "i400", "muted")
    a.text(678, 315, "approvals.", 13, "i400", "muted")
    a.text(678, 346, "Unmodified", 13, "i400", "faint")
    # below
    for x, t, l1, l2 in ((224, "upstream", "One model provider", "for turns no agent takes"), (452, "postgres", "ARTEX's database", "six read-only views")):
        a.window(x, 452, 204, 96, t, lit=False)
        a.text(x + 18, 513, l1, 13.5, "i500")
        a.text(x + 18, 531, l2, 12.5, "i400", "muted")
    return a


def routing(faces, theme):
    a = Art(faces, theme, 880, 440, "Where one model call goes", "A call from ARTEX reaches the route. Set to agent, the turn is queued, claimed and answered by your agent. If no agent is attached, or none claims the turn within 120 seconds, on_absent decides: fail, the default, returns an error that ARTEX retries; upstream sends the turn to the upstream provider; wait keeps it in the queue. Set to upstream, the route sends the call straight to the provider.")
    a.css = FLOW
    a.surface((620, 80, .6), rails=False)
    a.halo(330, 40, 500, 120, .7)
    # connectors
    a.arrow("M176 200H214", "signal", "signal")
    a.tip(213, 200, "r", "signal")
    a.arrow("M270 150V92H372", "accent", "accent")
    a.tip(371, 92, "r", "accent")
    a.path("M270 254V392H644", "faint", 1.3, "3 5")
    a.tip(643, 392, "r")
    a.arrow("M522 92H540", "accent")
    a.tip(539, 92, "r", "accent")
    a.arrow("M690 92H708", "accent")
    a.tip(707, 92, "r", "accent")
    a.arrow("M446 134V206")
    a.tip(446, 205, "d")
    a.arrow("M592 248H644", "signal")
    a.tip(643, 248, "r", "signal")
    a.path("M592 280H618V368H644", "faint", 1.3, "3 5")
    a.tip(643, 368, "r")
    a.path("M372 308H340V112H371", "faint", 1.3, "3 5")
    a.tip(371, 112, "r")

    def step(x, y, w, h, t, sub, c="accent", lit=False):
        for i in range(5):
            a.rect(x - i, y + 2 + i * 2, w + 2 * i, h, 9 + i, fill="shadow", op=num(theme["shade"] / 7))
        a.rect(x, y, w, h, 9, fill="url(#card)")
        a.rect(x + .5, y + .5, w - 1, h - 1, 8.5, stroke="url(#edge)" if lit else "line")
        a.dot(x + 18, y + 25.5, 3.5, c)
        a.text(x + 31, y + 30, t, 15, "i600")
        a.mono(x + 15, y + 55, sub, 12)

    step(28, 158, 148, 74, "ARTEX", "one model call", "signal")
    a.window(214, 150, 112, 104, "route")
    a.mono(230, 214, "agent", 13, "accent_text", bold=True)
    a.mono(230, 238, "upstream", 13)
    step(372, 56, 150, 74, "Queued", "brain_next", lit=True)
    step(540, 56, 150, 74, "Claimed", "brain_claim", lit=True)
    step(708, 56, 150, 74, "Answered", "brain_reply", lit=True)
    a.text(460, 160, "No agent attached, or no", 12.5, "i400", "muted")
    a.text(460, 178, "claim within 120 seconds", 12.5, "i400", "muted")
    a.window(372, 206, 220, 122, "on_absent")
    for i, (s, l, c) in enumerate((("fail", "default", "signal_text"), ("upstream", "", "muted"), ("wait", "back to the queue", "muted"))):
        a.mono(390, 268 + i * 22, s, 13, c, bold=i == 0)
        if l:
            a.text(574, 268 + i * 22, l, 12.5, "i400", "faint", "end")
    step(644, 212, 214, 74, "Error", "503, and ARTEX retries", "signal")
    step(644, 344, 214, 74, "Upstream answers", "one provider", "faint")
    a.mono(286, 380, "route: upstream", 12, "faint")
    return a


def chapter(n, title):
    def draw(faces, theme):
        a = Art(faces, theme, 880, 92, title, f"Part {n}: {title}.")
        a.surface(None, rails=False)
        a.glow(120, 92, 360, 70, [(0, "accent", .75), (.5, "accent", .22), (1, "accent", 0)], theme["halo"] * 1.3)
        a.rect(28.5, 28.5, 35, 35, 7, fill="chip", stroke="accent")
        a.mono(46, 50.700, f"0{n}", 13.5, "accent_text", "middle", bold=True)
        e = a.head(82, 56, title, 28)
        a.path(f"M{num(e + 24)} 46H{832 - 4 * 15}", "line", 1, "3 5")
        for i in range(4):
            a.rect(792 + i * 15, 42, 9, 9, 2, fill="accent" if i < n else "line")
        return a
    return draw


def closing(faces, theme):
    a = Art(faces, theme, 880, 210, "Pick up the next call", "The command an agent waits with: brain_next, wait_s 40.")
    a.css = "@keyframes caret{50%{opacity:0}}.caret{animation:caret 1.1s steps(1) infinite}"
    a.surface(None)
    a.glow(440, 210, 600, 150, [(0, "navy", .95), (.5, "navy", .45), (1, "navy", 0)])
    a.glow(440, 222, 430, 92, [(0, "accent", 1), (.4, "accent", .7), (.7, "accent", .2), (1, "accent", 0)], theme["glow"])
    a.head(440, 78, "Pick up the next call.", 34, "middle")
    s = "brain_next wait_s=40"
    w = a.width(s, 13.5, "m500") + 58
    x = 440 - w / 2
    a.rect(x + .5, 104.5, w - 1, 37, 7, fill="bg", stroke="line")
    a.tip(x + 20, 123, "r", "accent")
    e = a.mono(x + 32, 128, s, 13.5, "text", bold=True)
    a.rect(e + 4, 115, 7, 16, fill="accent", extra=' class="caret"')
    return a


PICTURES = {"hero": hero, "jobs": jobs, "job": job, "wiring": wiring, "routing": routing, "closing": closing,
            "part-1": chapter(1, "The idea"), "part-2": chapter(2, "Get it running"),
            "part-3": chapter(3, "Use it"), "part-4": chapter(4, "Look it up")}


def main():
    p = argparse.ArgumentParser(description="Draw the README's pictures.")
    p.add_argument("--fonts", required=True, type=pathlib.Path)
    p.add_argument("--out", type=pathlib.Path, default=pathlib.Path(__file__).parent)
    p.add_argument("names", nargs="*", metavar="picture", help=", ".join(PICTURES))
    o = p.parse_args()
    if unknown := set(o.names) - set(PICTURES):
        p.error(f"unknown picture: {', '.join(sorted(unknown))}")
    faces = {k: Face(o.fonts / f, k) for k, f in (("i400", "Inter-400.woff2"), ("i500", "Inter-500.woff2"), ("i600", "Inter-600.woff2"), ("m400", "JetBrainsMono-400.woff2"), ("m500", "JetBrainsMono-500.woff2"))}
    for name in o.names or PICTURES:
        for theme in (DARK, LIGHT):
            (o.out / f"{name}-{theme['name']}.svg").write_text(PICTURES[name](faces, theme).svg(), encoding="utf-8")


if __name__ == "__main__":
    main()
