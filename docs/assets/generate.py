#!/usr/bin/env python3
"""Draw the pictures in this repository's README.

    python3 docs/assets/generate.py            # all of them
    python3 docs/assets/generate.py hero job   # only these

Each picture is written twice next to this file, <name>-dark.svg and
<name>-light.svg, from the palettes NIGHT and DAY. Standard library only.

The idea is a telephone switchboard. The colours carry meaning: amber is
ARTEX's side, teal the agent's, blue the upstream provider, grey everything
else. GitHub shows SVGs as images, without external fonts or scripts, so the
lettering is drawn as strokes and the animation is CSS, which stops when the
reader asks for reduced motion. Shadows are stacked translucent strokes: a
blur filter would be redrawn on every frame.
"""
import math
import pathlib
import random
import re
import sys
from xml.sax.saxutils import escape

E = 'M54 -34A27 34 0 1 1 0 -34A27 34 0 1 1 54 -34'
# A single-stroke alphabet, like engraved instrument panels: letter -> (width, path).
# Cap height 100, baseline 0, y pointing down.
G = {'A': (66, 'M0 0L33 -100L66 0M12 -36H54'), 'B': (62, 'M0 -52H34A24 24 0 0 0 34 -100H0V0H36A26 26 0 0 0 36 -52'), 'C': (64, 'M64 -70A32 32 0 0 0 0 -68V-32A32 32 0 0 0 64 -30'), 'D': (64, 'M0 0V-100H26A38 38 0 0 1 64 -62V-38A38 38 0 0 1 26 0Z'), 'E': (56, 'M56 0H0V-100H56M0 -52H46'), 'F': (54, 'M0 0V-100H54M0 -52H44'), 'G': (64, 'M64 -70A32 32 0 0 0 0 -68V-32A32 32 0 0 0 64 -32V-46H38'), 'H': (64, 'M0 0V-100M64 0V-100M0 -52H64'), 'I': (0, 'M0 0V-100'), 'J': (44, 'M44 -100V-24A22 24 0 0 1 0 -24'), 'K': (62, 'M0 0V-100M60 -100L0 -42M20 -60L62 0'), 'L': (52, 'M0 -100V0H52'), 'M': (76, 'M0 0V-100L38 -34L76 -100V0'), 'N': (64, 'M0 0V-100L64 0V-100'), 'O': (64, 'M0 -68A32 32 0 0 1 64 -68V-32A32 32 0 0 1 0 -32Z'), 'P': (63, 'M0 0V-100H36A27 27 0 0 1 36 -46H0'), 'Q': (66, 'M0 -68A32 32 0 0 1 64 -68V-32A32 32 0 0 1 0 -32ZM40 -24L66 4'), 'R': (63, 'M0 0V-100H36A27 27 0 0 1 36 -46H0M34 -46L62 0'), 'S': (59, 'M57 -78A28 24 0 0 0 30 -100A27 24.500 0 0 0 30 -51A29 25.500 0 0 1 30 0A30 24 0 0 1 0 -22'), 'T': (64, 'M0 -100H64M32 -100V0'), 'U': (64, 'M0 -100V-32A32 32 0 0 0 64 -32V-100'), 'V': (66, 'M0 -100L33 0L66 -100'), 'W': (88, 'M0 -100L22 0L44 -72L66 0L88 -100'), 'X': (62, 'M0 -100L62 0M62 -100L0 0'), 'Y': (64, 'M0 -100L32 -50L64 -100M32 -50V0'), 'Z': (60, 'M0 -100H60L0 0H60'), '0': (58, 'M0 -70A29 30 0 0 1 58 -70V-30A29 30 0 0 1 0 -30Z'), '1': (20, 'M0 -82L20 -100V0'), '2': (58, 'M0 -74A28 27 0 0 1 56 -72C56 -48 0 -30 0 0H58'), '3': (57, 'M2 -80A26 24 0 1 1 27 -53A29 26.500 0 1 1 0 -22'), '4': (60, 'M44 0V-100L0 -30H60'), '5': (58, 'M54 -100H8L4 -56A29.500 30 0 1 1 0 -20'), '6': (58, 'M48 -98C18 -92 0 -64 0 -32M58 -31A29 31 0 1 1 0 -31A29 31 0 1 1 58 -31'), '7': (58, 'M0 -100H58L20 0'), '8': (58, 'M29 -54A25 23 0 1 1 29 -100A25 23 0 1 1 29 -54A29 27 0 1 1 29 0A29 27 0 1 1 29 -54'), '9': (58, 'M10 -2C40 -8 58 -36 58 -68M58 -69A29 31 0 1 1 0 -69A29 31 0 1 1 58 -69'), 'a': (54, E + 'M54 -68V0'), 'b': (54, E + 'M0 -100V0'), 'c': (49, 'M49 -53A28 34 0 1 0 49 -15'), 'd': (54, E + 'M54 -100V0'), 'e': (54, 'M0 -36H54A27 34 0 1 0 48 -12'), 'f': (36, 'M38 -100C18 -102 14 -92 14 -78V0M0 -66H34'), 'g': (54, E + 'M54 -68V4A27 24 0 0 1 2 12'), 'h': (52, 'M0 -100V0M0 -38A26 30 0 0 1 52 -38V0'), 'i': (0, 'M0 -68V0M0 -95V-93'), 'j': (8, 'M8 -68V10A16 16 0 0 1 -8 26M8 -95V-93'), 'k': (47, 'M0 -100V0M45 -68L0 -26M15 -40L47 0'), 'l': (0, 'M0 -100V0'), 'm': (80, 'M0 -68V0M0 -42A20 26 0 0 1 40 -42V0M40 -42A20 26 0 0 1 80 -42V0'), 'n': (52, 'M0 -68V0M0 -38A26 30 0 0 1 52 -38V0'), 'o': (54, E), 'p': (54, E + 'M0 -68V30'), 'q': (54, E + 'M54 -68V30'), 'r': (34, 'M0 -68V0M0 -36C4 -58 16 -68 34 -66'), 's': (47, 'M45 -53A22 16 0 0 0 23 -68A21 16.500 0 0 0 23 -35A24 17.500 0 0 1 23 0A24 17 0 0 1 0 -15'), 't': (35, 'M13 -92V-18A18 18 0 0 0 31 0H35M0 -66H33'), 'u': (52, 'M0 -68V-28A26 28 0 0 0 52 -28M52 -68V0'), 'v': (52, 'M0 -68L26 0L52 -68'), 'w': (74, 'M0 -68L18 0L37 -56L56 0L74 -68'), 'x': (50, 'M0 -68L50 0M50 -68L0 0'), 'y': (54, 'M0 -68L28 -2M54 -68L18 26'), 'z': (48, 'M0 -68H48L0 0H48'), ' ': (26, ''), '.': (0, 'M0 -2V0'), ',': (6, 'M6 -4L0 16'), ':': (0, 'M0 -60V-58M0 -2V0'), ';': (6, 'M6 -60V-58M6 -4L0 16'), '-': (34, 'M0 -42H34'), '_': (54, 'M0 12H54'), '/': (42, 'M0 10L42 -106'), '(': (20, 'M20 -112C-6 -80 -6 -14 20 18'), ')': (20, 'M0 -112C26 -80 26 -14 0 18'), '[': (18, 'M18 -108H0V14H18'), ']': (18, 'M0 -108H18V14H0'), '#': (62, 'M22 -92L10 0M52 -92L40 0M4 -62H62M0 -30H58'), '+': (50, 'M0 -42H50M25 -67V-17'), '=': (46, 'M0 -54H46M0 -30H46'), '·': (0, 'M0 -43V-41'), '→': (66, 'M0 -42H66M44 -62L66 -42L44 -22'), '←': (66, 'M66 -42H0M22 -62L0 -42L22 -22'), '<': (44, 'M44 -76L0 -42L44 -8'), '>': (44, 'M0 -76L44 -42L0 -8'), "'": (0, 'M0 -104V-82'), '"': (16, 'M0 -104V-82M16 -104V-82'), '%': (70, 'M66 -100L4 0M26 -80A13 18 0 1 1 0 -80A13 18 0 1 1 26 -80M70 -20A13 18 0 1 1 44 -20A13 18 0 1 1 70 -20'), '✓': (60, 'M0 -40L22 -8L60 -84'), '×': (44, 'M0 -64L44 -20M44 -64L0 -20'), '|': (0, 'M0 -110V16'), '?': (50, 'M0 -74A25 26 0 1 1 25 -50V-28M25 -2V0'), '!': (0, 'M0 -100V-28M0 -2V0'), '&': (70, 'M70 0L16 -72A19 19 0 1 1 46 -72L10 -40A24 24 0 0 0 30 0C48 0 62 -18 66 -40'), '*': (40, 'M20 -100V-56M2 -90L38 -66M38 -90L2 -66'), '…': (56, 'M0 -2V0M28 -2V0M56 -2V0'), '~': (50, 'M0 -36C12 -56 24 -52 28 -42S42 -30 50 -48')}
GAP = 25


def n(v):
    """A number as short as SVG allows."""
    s = f'{v:.2f}'.rstrip('0').rstrip('.')
    return '0' if s in ('-0', '') else s


def width(s, size, track=0):
    """Width of a line of lettering at cap height size."""
    return (sum((G[c][0] for c in s)) + (GAP + track) * (len(s) - 1)) * size / 100 if s else 0


def glyphs(s, x, y, size, track=0):
    """The strokes of a line of lettering, as one path."""
    out = []
    k = size / 100
    cx = x
    for c in s:
        w, p = G[c]

        def tr(m):
            op = m[1]
            v = [float(t) for t in re.findall('-?\\d+(?:\\.\\d+)?', m[2])]
            if op in 'MLCS':
                v = [cx + a * k if i % 2 == 0 else y + a * k for i, a in enumerate(v)]
            elif op == 'H':
                v = [cx + v[0] * k]
            elif op == 'V':
                v = [y + v[0] * k]
            elif op == 'A':
                v = [v[0] * k, v[1] * k, 0, int(v[3]), int(v[4]), cx + v[5] * k, y + v[6] * k]
            return op + ' '.join((n(a) for a in v))
        out.append(re.sub('([MLCSHVA])([^MLCSHVAZ]*)', tr, p))
        cx += (w + GAP + track) * k
    return ''.join(out)


def text(s, x, y, size=14, fill='#000', anchor='start', weight=None, track=0, op=None, cls=None):
    """size is the cap height; engraved strokes have round ends."""
    w = width(s, size, track)
    x = {'start': x, 'middle': x - w / 2, 'end': x - w}[anchor]
    sw = weight or max(size * 0.125, 1.25)
    o = f' opacity="{op}"' if op else ''
    c = f' class="{cls}"' if cls else ''
    return f'<path d="{glyphs(s, x, y, size, track)}" fill="none" stroke="{fill}" stroke-width="{n(sw)}" stroke-linecap="round" stroke-linejoin="round"{o}{c}/>\n'

NIGHT = dict(name='dark', panel0='#1b2230', panel1='#0d121b', edge='#39465c', edge2='#05080d', hole='#04070c', rim='#3a4557', rim2='#151c28', ink='#dfe7f0', ink2='#a3b1c2', ink3='#71809a', plate0='#242d3d', plate1='#161d29', shadow='#000', shop='.62', brass0='#fff1c9', brass1='#d9a95b', brass2='#7a5423', steel0='#f4f8fb', steel1='#9fb0c0', steel2='#43505f', amber=('#ffb63d', '#e08a12', '#7a4204', '#ffe9b8'), teal=('#2fd8c1', '#109a8a', '#04504a', '#c6fff4'), blue=('#6ca8ff', '#2f6fdd', '#123a82', '#dceaff'), glow='.95', lampoff='#2a3140', grey=('#9fb0c2', '#6f8296', '#2f3b49', '#eef4f9'), paper0='#e9e6dc', paper1='#d3d0c4', pink='#24303f')
DAY = dict(name='light', panel0='#dfe8ec', panel1='#c3d1d8', edge='#f6fafb', edge2='#8ea2ad', hole='#1b252c', rim='#8c9da7', rim2='#eef4f6', ink='#17262f', ink2='#3c505c', ink3='#5b707c', plate0='#f3f7f8', plate1='#dbe5e9', shadow='#142a36', shop='.38', brass0='#fff4d2', brass1='#d3a04c', brass2='#7d5520', steel0='#ffffff', steel1='#a9b8c2', steel2='#566672', amber=('#f6a21c', '#cf7a05', '#7f4503', '#ffe6ad'), teal=('#12b3a0', '#0a8376', '#045048', '#b9f6ec'), blue=('#4b8df0', '#2563c9', '#143f8a', '#d3e4ff'), glow='.8', lampoff='#b3c1c9', grey=('#8fa2b1', '#647888', '#33424e', '#f2f7fa'), paper0='#ffffff', paper1='#eef1f0', pink='#24303f')


def head(w, h, title, desc, css='', defs=''):
    """The opening of an SVG file, with a title and description for screen readers."""
    return f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {w} {h}" width="{w}" height="{h}" role="img" aria-labelledby="t d">\n<title id="t">{escape(title)}</title>\n<desc id="d">{escape(desc)}</desc>\n' + (f'<style>{css}</style>\n' if css else '') + f'<defs>{defs}</defs>\n'


def defs(P):
    """Gradients shared by all pictures."""
    d = ''

    def lg(i, stops, x1=0, y1=0, x2=0, y2=1):
        return f'<linearGradient id="{i}" x1="{x1}" y1="{y1}" x2="{x2}" y2="{y2}">' + ''.join((f'<stop offset="{o}" stop-color="{c}"/>' for o, c in stops)) + '</linearGradient>'
    d += lg('panel', [(0, P['panel0']), (1, P['panel1'])])
    d += lg('plate', [(0, P['plate0']), (1, P['plate1'])])
    d += lg('paper', [(0, P['paper0']), (1, P['paper1'])])
    d += lg('brassv', [(0, P['brass2']), (0.18, P['brass1']), (0.36, P['brass0']), (0.58, P['brass1']), (1, P['brass2'])])
    d += lg('steelv', [(0, P['steel2']), (0.2, P['steel1']), (0.36, P['steel0']), (0.6, P['steel1']), (1, P['steel2'])])
    d += lg('brassd', [(0, P['brass0']), (0.45, P['brass1']), (1, P['brass2'])], 0, 0, 1, 1)
    d += lg('steeld', [(0, P['steel0']), (0.45, P['steel1']), (1, P['steel2'])], 0, 0, 1, 1)
    d += lg('brassr', [(0, P['brass2']), (0.55, P['brass1']), (1, P['brass0'])], 0, 0, 1, 1)
    d += lg('rimd', [(0, P['rim2']), (1, P['rim'])], 0, 0, 1, 1)
    for k in ('amber', 'teal', 'blue', 'grey'):
        a, b, c, hi = P[k]
        d += f'<radialGradient id="lamp-{k}" cx=".4" cy=".36" r=".7"><stop offset="0" stop-color="{hi}"/><stop offset=".45" stop-color="{a}"/><stop offset="1" stop-color="{b}"/></radialGradient><radialGradient id="halo-{k}"><stop offset="0" stop-color="{a}" stop-opacity=".75"/><stop offset=".45" stop-color="{a}" stop-opacity=".22"/><stop offset="1" stop-color="{a}" stop-opacity="0"/></radialGradient>'
        d += lg(f'boot-{k}', [(0, c), (0.22, b), (0.4, a), (0.62, b), (1, c)])
    d += f'''<radialGradient id="light" cx=".3" cy="0" r="1"><stop offset="0" stop-color="#fff" stop-opacity="{('.13' if P['name'] == 'dark' else '.6')}"/><stop offset="1" stop-color="#fff" stop-opacity="0"/></radialGradient>'''
    d += '<linearGradient id="bake" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="#6a7688"/><stop offset=".4" stop-color="#27303d"/><stop offset="1" stop-color="#0b0f15"/></linearGradient><linearGradient id="bakei" x1="0" y1="0" x2="1" y2="1"><stop offset="0" stop-color="#141b25"/><stop offset="1" stop-color="#3a4656"/></linearGradient>'
    d += f'''<radialGradient id="drop"><stop offset=".45" stop-color="{P['shadow']}" stop-opacity="{P['shop']}"/><stop offset="1" stop-color="{P['shadow']}" stop-opacity="0"/></radialGradient>'''
    return d


def bez(p0, p1, p2, p3, k=26):
    for i in range(k):
        t = i / k
        u = 1 - t
        yield (u ** 3 * p0[0] + 3 * u * u * t * p1[0] + 3 * u * t * t * p2[0] + t ** 3 * p3[0], u ** 3 * p0[1] + 3 * u * u * t * p1[1] + 3 * u * t * t * p2[1] + t ** 3 * p3[1])


class Cord:
    """pts: start point, then triples of cubic control points."""

    def __init__(s, pts, f=lambda x, y: (x, y)):
        s.p = [f(*q) for q in pts]
        s.s = []
        for i in range(0, len(s.p) - 1, 3):
            s.s += list(bez(*s.p[i:i + 4]))
        s.s.append(s.p[-1])
        s.L = [0]
        for a, b in zip(s.s, s.s[1:]):
            s.L.append(s.L[-1] + math.dist(a, b))

    @property
    def d(s):
        return 'M' + f'{n(s.p[0][0])} {n(s.p[0][1])}' + ''.join(('C' + ' '.join((f'{n(x)} {n(y)}' for x, y in s.p[i:i + 3])) for i in range(1, len(s.p), 3)))

    def at(s, l):
        l = min(max(l, 0), s.L[-1])
        i = max(1, next((i for i, v in enumerate(s.L) if v >= l)))
        a, b = (s.s[i - 1], s.s[i])
        t = (l - s.L[i - 1]) / (s.L[i] - s.L[i - 1] or 1)
        return (a[0] + (b[0] - a[0]) * t, a[1] + (b[1] - a[1]) * t)

    def sub(s, a, b):
        q = [s.at(a)] + [p for p, l in zip(s.s, s.L) if a < l < b] + [s.at(b)]
        return 'M' + 'L'.join((f'{n(x)} {n(y)}' for x, y in q))

    def crossings(s, skip=60):
        out = []
        S = s.s
        for i in range(len(S) - 1):
            for j in range(i + 2, len(S) - 1):
                if s.L[j] - s.L[i] < skip:
                    continue
                (x1, y1), (x2, y2), (x3, y3), (x4, y4) = (S[i], S[i + 1], S[j], S[j + 1])
                D = (x2 - x1) * (y4 - y3) - (y2 - y1) * (x4 - x3)
                if abs(D) < 1e-09:
                    continue
                t = ((x3 - x1) * (y4 - y3) - (y3 - y1) * (x4 - x3)) / D
                u = ((x3 - x1) * (y2 - y1) - (y3 - y1) * (x2 - x1)) / D
                if 0 <= t < 1 and 0 <= u < 1:
                    sn = abs(D) / (math.dist(S[i], S[i + 1]) * math.dist(S[j], S[j + 1]))
                    out.append((s.L[i], s.L[j], min(1 / max(sn, 0.2), 3.2)))
        return out


def shade(P, d, w, dx, dy, k=1, spread=1.9, steps=9, cap='round'):
    """A soft shadow without a filter: translucent strokes of growing width."""
    o = 1 - (1 - float(P['shop']) * k) ** (1 / steps)
    return f'''<g transform="translate({n(dx)} {n(dy)})" fill="none" stroke="{P['shadow']}" stroke-opacity="{o:.3f}" stroke-linecap="{cap}" stroke-linejoin="round">''' + ''.join((f'<path d="{d}" stroke-width="{n(w * (0.55 + (spread - 0.55) * i / (steps - 1)))}"/>' for i in range(steps))) + '</g>'


def layers(d, c, w, cap='round', phase=0, db=None, dk=None):
    """The strokes that make up a braided cord."""
    a, b, k, hi = c
    r = f'fill="none" stroke-linecap="{cap}" stroke-linejoin="round"'
    return f'<path d="{dk or d}" {r} stroke="{k}" stroke-width="{n(w)}"/><path d="{db or d}" {r} stroke="{b}" stroke-width="{n(w * 0.86)}"/><path d="{d}" {r} stroke="{a}" stroke-width="{n(w * 0.56)}" transform="translate({n(-w * 0.07)} {n(-w * 0.09)})"/><path d="{d}" fill="none" stroke="{k}" stroke-opacity=".3" stroke-width="{n(w * 0.86)}" stroke-dasharray="{n(w * 0.07)} {n(w * 0.13)}" stroke-dashoffset="{n(phase % (w * 0.2))}"/><path d="{d}" {r} stroke="{hi}" stroke-opacity=".72" stroke-width="{n(w * 0.12)}" transform="translate({n(-w * 0.17)} {n(-w * 0.2)})"/>\n'


def cord(P, C, key, w=23, lift=1, ends='round'):
    """A braided cord with its shadow, crossing over itself where it must."""
    d = C.d
    o = shade(P, d, w, 9 * lift, 15 * lift, 0.8) + shade(P, d, w, 3, 5, 0.55, 1.35, 3) + '\n' + layers(d, P[key], w, ends)
    for i, j, k in C.crossings():
        h = w * (0.62 * k + 0.62)
        a = max(j - h, 0)
        o += shade(P, C.sub(j - w * 0.6 * k, j + w * 0.6 * k), w, 2, 3, 0.9, 1.6, 4, 'butt') + layers(C.sub(a, j + h), P[key], w, 'butt', a, C.sub(a + 0.8, j + h - 0.8), C.sub(a + 1.8, j + h - 1.8))
    return o


def jack(x, y, r=15):
    """An empty brass jack."""
    return f'<circle cx="{n(x)}" cy="{n(y)}" r="{n(r)}" fill="url(#brassd)"/><circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 0.8)}" fill="url(#brassr)"/><circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 0.56)}" fill="#05080c"/><path d="M{n(x - r * 0.4)} {n(y + r * 0.4)}A{n(r * 0.56)} {n(r * 0.56)} 0 0 0 {n(x + r * 0.4)} {n(y + r * 0.4)}" fill="none" stroke="#fff" stroke-opacity=".28" stroke-width="{n(r * 0.09)}"/>\n'


def plugged(P, x, y, key, r=17):
    """A plug pushed into the panel, seen from the front."""
    return f'<circle cx="{n(x + r * 0.25)}" cy="{n(y + r * 0.45)}" r="{n(r * 1.75)}" fill="url(#drop)"/><circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 1.24)}" fill="url(#brassd)"/><circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 1.05)}" fill="url(#brassr)"/><circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 0.9)}" fill="{P[key][2]}"/><circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 0.8)}" fill="url(#lamp-{key})"/><circle cx="{n(x - r * 0.22)}" cy="{n(y - r * 0.26)}" r="{n(r * 0.2)}" fill="#fff" fill-opacity=".6"/>\n'


def lamp(P, x, y, key, r=8, on=True, cls=''):
    """An indicator lamp, lit or dark."""
    c = f' class="{cls}"' if cls else ''
    o = f'<circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 1.35)}" fill="url(#steeld)"/><circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 1.08)}" fill="#0a0f16"/>'
    if on:
        o += f'''<g{c}><circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 5)}" fill="url(#halo-{key})" opacity="{P['glow']}"/><circle cx="{n(x)}" cy="{n(y)}" r="{n(r)}" fill="url(#lamp-{key})"/></g>'''
    else:
        o += f'''<circle cx="{n(x)}" cy="{n(y)}" r="{n(r)}" fill="{P['lampoff']}"/>'''
    return o + f'<ellipse cx="{n(x - r * 0.28)}" cy="{n(y - r * 0.36)}" rx="{n(r * 0.34)}" ry="{n(r * 0.22)}" fill="#fff" fill-opacity=".7"/>\n'


def screw(x, y, r=8, a=35):
    """A slotted screw."""
    return f'<circle cx="{x}" cy="{y}" r="{r}" fill="url(#steeld)"/><circle cx="{x}" cy="{y}" r="{r - 1.5}" fill="url(#steelv)" fill-opacity=".55"/><path d="M{x - r + 2.5} {y}H{x + r - 2.5}" stroke="#1a222c" stroke-width="2" transform="rotate({a} {x} {y})"/>\n'


def panel(P, w, h, r=26):
    """The panel every picture is mounted on."""
    return f'''<rect x="1" y="1" width="{w - 2}" height="{h - 2}" rx="{r}" fill="url(#panel)"/><rect x="1" y="1" width="{w - 2}" height="{h - 2}" rx="{r}" fill="url(#light)"/><rect x="2" y="2" width="{w - 4}" height="{h - 4}" rx="{r - 1}" fill="none" stroke="{P['edge']}" stroke-width="2"/><rect x="1" y="1" width="{w - 2}" height="{h - 2}" rx="{r}" fill="none" stroke="{P['edge2']}" stroke-width="1.5"/>\n'''


def plate(P, x, y, w, h, r=7, screws=False):
    """A raised label plate."""
    o = f'''<rect x="{n(x + 1)}" y="{n(y + 3)}" width="{n(w)}" height="{n(h)}" rx="{r}" fill="{P['shadow']}" fill-opacity=".35"/><rect x="{n(x)}" y="{n(y)}" width="{n(w)}" height="{n(h)}" rx="{r}" fill="url(#plate)" stroke="{P['rim']}" stroke-opacity=".7"/>'''
    return o + '\n'


def sideplug(P, x, y, key, ang=180, k=1):
    """A loose plug seen from the side; (x, y) is where its cord enters."""
    a, b, c, hi = P[key]
    t = math.radians(ang)
    return shade(P, f'M{n(x)} {n(y)}L{n(x + 98 * k * math.cos(t))} {n(y + 98 * k * math.sin(t))}', 20 * k, 5 * k, 8 * k) + (f'<g transform="translate({n(x)} {n(y)}) rotate({ang}) scale({k})"><path d="M-4 -8L14 -13H50V13H14L-4 8Z" fill="url(#boot-{key})" stroke="{c}" stroke-linejoin="round"/>' + ''.join((f'<path d="M{18 + i * 6} -12V12" stroke="{c}" stroke-opacity=".5" stroke-width="2"/>' for i in range(3))) + '<rect x="50" y="-11" width="6" height="22" fill="url(#steelv)"/><rect x="56" y="-6.5" width="26" height="13" fill="url(#brassv)"/><rect x="82" y="-6.5" width="3" height="13" fill="#10161e"/><path d="M85 -6.500H93C96 -6.500 96 -4.500 98 -4.500C102 -5.500 107 -4 107 0S102 5.500 98 4.500C96 4.500 96 6.500 93 6.500H85Z" fill="url(#brassv)"/></g>\n')


def knob(P, x, y, r, ang, marks=()):
    """A fluted selector knob. ang and marks are degrees, 0 = right, -90 = up."""
    o = f'<circle cx="{n(x + r * 0.12)}" cy="{n(y + r * 0.3)}" r="{n(r * 1.62)}" fill="url(#drop)"/>'
    for m in marks:
        t = math.radians(m)
        o += f'''<path d="M{n(x + r * 1.2 * math.cos(t))} {n(y + r * 1.2 * math.sin(t))}L{n(x + r * 1.36 * math.cos(t))} {n(y + r * 1.36 * math.sin(t))}" stroke="{P['ink']}" stroke-width="{n(max(r * 0.05, 2))}" stroke-linecap="round"/>'''
    k = 22
    d = ''.join((('M' if i == 0 else 'L') + f'{n(x + r * (1 if i % 2 else 0.93) * math.cos(math.pi * i / k))} {n(y + r * (1 if i % 2 else 0.93) * math.sin(math.pi * i / k))}' for i in range(2 * k))) + 'Z'
    o += f'<path d="{d}" fill="#0b0f15"/><path d="{d}" fill="url(#bake)"/><circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 0.76)}" fill="#0a0e14"/><circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 0.73)}" fill="url(#bakei)"/><circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 0.5)}" fill="url(#brassd)"/><circle cx="{n(x)}" cy="{n(y)}" r="{n(r * 0.45)}" fill="url(#brassr)" fill-opacity=".75"/>'
    t = math.radians(ang)
    o += f'<path d="M{n(x + r * 0.5 * math.cos(t))} {n(y + r * 0.5 * math.sin(t))}L{n(x + r * 0.95 * math.cos(t))} {n(y + r * 0.95 * math.sin(t))}" stroke="#fff" stroke-width="{n(r * 0.09)}" stroke-linecap="round"/>'
    return o + '\n'


def pulse(P, C, key, cls, w=24):
    """A light that travels along a cord; cls picks its animation."""
    return f'<g fill="none" stroke-linecap="round" stroke="{P[key][3]}"><path d="{C.d}" pathLength="1000" class="{cls}" stroke-width="{n(w * 1.25)}" stroke-opacity=".16"/><path d="{C.d}" pathLength="1000" class="{cls}" stroke-width="{n(w * 0.8)}" stroke-opacity=".34"/><path d="{C.d}" pathLength="1000" class="{cls}" stroke="#fff" stroke-width="{n(w * 0.33)}"/></g>\n'


# The name
W, H = (1280, 600)
NAME_X, NAME_Y, K = (62, 388, 1.0)
SLANT = 0.13


def letter(x, y):
    """Map a stroke point of the name to the panel, slanted."""
    return (NAME_X + (x - y * SLANT) * K, NAME_Y + y * K)

ARTEX = [(116, -98), (106, -60), (92, 0), (47, 0), (17, 0), (0, -22), (0, -50), (0, -80), (20, -102), (48, -102), (90, -102), (96, -2), (136, -2), (166, -2), (174, -60), (180, -98), (184, -128), (158, -130), (163, -104), (168, -80), (196, -90), (214, -92), (240, -94), (208, -2), (252, -2), (290, -2), (316, -120), (318, -168), (319, -198), (292, -198), (290, -166), (286, -110), (280, -2), (324, -2), (356, -2), (412, -40), (412, -74), (412, -96), (396, -104), (380, -104), (354, -104), (341, -78), (341, -50), (341, -20), (358, 0), (386, 0), (430, 0), (440, -104), (474, -104), (512, -104), (504, 0), (546, 0), (576, 0), (578, -50), (612, -50)]
MCP_M = [(704, -50), (730, -50), (722, -104), (744, -104), (762, -104), (758, -60), (756, -10), (756, 4), (764, 4), (765, -10), (768, -60), (778, -104), (800, -104), (820, -104), (816, -60), (814, -10), (814, 4), (822, 4), (823, -10), (826, -60), (836, -104), (858, -104), (880, -104), (874, -60), (872, -28), (871, -8), (880, 0), (894, -2)]
MCP_CP = [(990, -80), (982, -97), (967, -104), (953, -104), (923, -104), (909, -80), (909, -50), (909, -20), (925, 0), (953, 0), (990, 0), (1024, -3), (1072, -1), (1112, 0), (1132, -24), (1132, -52), (1132, -84), (1112, -104), (1080, -104), (1046, -104), (1036, -82), (1034, -50), (1031, -6), (1028, 36), (1024, 80)]


def hero(P):
    """The switchboard: the name written in patch cord."""
    css = '@keyframes a{0%{stroke-dashoffset:0;opacity:0}3%{opacity:1}34%{opacity:1}38%,to{stroke-dashoffset:-1030;opacity:0}}@keyframes b{0%,36%{stroke-dashoffset:0;opacity:0}40%{opacity:1}56%{opacity:1}60%,to{stroke-dashoffset:-1040;opacity:0}}@keyframes c{0%,58%{stroke-dashoffset:0;opacity:0}61%{opacity:1}84%{opacity:1}88%,to{stroke-dashoffset:-1040;opacity:0}}@keyframes l{0%,84%,to{opacity:.7}90%{opacity:1}}@keyframes k{0%,30%,48%,to{opacity:.62}38%{opacity:1}}.p{stroke-dasharray:34 1100;animation:a 7s linear infinite}.q{animation-name:b}.r{animation-name:c}.l{animation:l 7s ease-in-out infinite}.k{animation:k 7s ease-in-out infinite}@media(prefers-reduced-motion:reduce){.p{display:none}.l,.k{animation:none}}'
    o = head(W, H, 'artex-mcp', 'A telephone switchboard. An amber patch cord, plugged in at ARTEX, writes the word artex. Its plug is the hyphen. A teal cord writes mcp and runs to the jack of an agent, Claude Code; Codex and Hermes have jacks beside it. A blue cord to the upstream provider hangs ready as the fallback.', css, defs(P))
    o += panel(P, W, H)
    o += f'''<defs><g id="h"><circle r="7.6" fill="url(#rimd)"/><circle r="5" fill="{P['hole']}"/></g></defs>'''
    rnd = random.Random(8790)
    g = ''
    for r in range(10):
        for c in range(30):
            x, y = (60 + c * 40, 92 + r * 42)
            if x > 1236 or (r < 2 and (c >= 20 or c <= 8)):
                continue
            g += f'<use href="#h" x="{x}" y="{y}"/>'
    o += f'''<g opacity="{('.8' if P is NIGHT else '.72')}">{g}</g>\n'''
    for x, y, a in ((26, 26, 30), (W - 26, 26, -20), (26, H - 26, 70), (W - 26, H - 26, 15)):
        o += screw(x, y, 9, a)
    o += plate(P, 60, 44, 316, 108)
    o += text('ARTEX', 80, 80, 19, P['ink'], track=6, weight=2.6) + text('MODEL PORT :8790', 80, 104, 9.5, P['ink3'], track=4)
    for i, nm in enumerate(('GOALS', 'PLANNER', 'WORKER', 'MAIN')):
        x = 98 + i * 78
        o += lamp(P, x, 124, 'amber', 5, on=i == 1, cls='k' if i == 1 else '')
        o += text(nm, x, 145, 7.6, P['ink2'], 'middle', track=2, weight=1.25)
    AX, AY = (884, 44)
    o += plate(P, AX, AY, 336, 108)
    o += text('AGENTS', AX + 20, 80, 19, P['ink'], track=6, weight=2.6) + text('MCP PORT :8795', AX + 316, 80, 9.5, P['ink3'], 'end', track=4)
    jx = [AX + 54, AX + 150, AX + 266]
    for i, nm in enumerate(('HERMES', 'CODEX', 'CLAUDE CODE')):
        o += text(nm, jx[i], 106, 7.6, P['ink2'], 'middle', track=2, weight=1.25)
        o += jack(jx[i], 131, 13)
        o += lamp(P, jx[i] - 30, 131, 'teal', 5.5, cls='l' if i == 2 else '')
    o += plate(P, 806, 518, 196, 56)
    o += text('UPSTREAM', 852, 543, 12, P['ink'], track=5, weight=1.9) + text('FALLBACK', 852, 561, 8, P['ink3'], track=4)
    o += lamp(P, 984, 556, 'blue', 5)
    U = Cord([(830, 546), (806, 572), (770, 566), (736, 548), (706, 532), (668, 532), (640, 548), (622, 558), (606, 560), (588, 558)])
    o += cord(P, U, 'blue', 14, lift=0.6) + plugged(P, 830, 546, 'blue', 10) + sideplug(P, 588, 558, 'blue', 186, 0.78)
    t = 'MCP CONTROL AND BRAIN PORT FOR ARTEX'
    o += plate(P, 60, 518, width(t, 10.5, 7) + 40, 56) + text(t, 80, 551, 10.5, P['ink'], track=7, weight=1.6)
    a = Cord(ARTEX, letter)
    m = Cord(MCP_M, letter)
    c = Cord(MCP_CP, letter)
    e = c.p[-1]
    JX, JY = (jx[2], 131)
    c = Cord(c.p + [(e[0] - 6, e[1] + 44), (e[0] + 22, e[1] + 62), (e[0] + 66, e[1] + 56), (1210, NAME_Y + 122), (1244, NAME_Y + 10), (1244, 300), (1244, 236), (1196, 226), (JX, JY)])
    o += cord(P, a, 'amber', 24)
    for q, k in (([(262, -122), (290, -114), (320, -114), (352, -124)], 'amber'), ([(548, -98), (528, -70), (486, -20), (456, -4)], 'amber')):
        j = Cord(q, letter)
        o += cord(P, j, k, 20)
        for x, y in (j.p[0], j.p[-1]):
            o += plugged(P, x, y, k, 11)
    o += plugged(P, *a.p[0], 'amber', 15)
    o += cord(P, m, 'teal', 24) + cord(P, c, 'teal', 24)
    o += plugged(P, *m.p[-1], 'teal', 14) + plugged(P, *c.p[0], 'teal', 14) + plugged(P, JX, JY, 'teal', 12)
    y = NAME_Y - 50
    x0 = a.p[-1][0]
    x1 = m.p[0][0]
    mid = (x0 + x1) / 2
    o += shade(P, f'M{n(x0)} {y}H{n(x1)}', 34, 6, 13)
    o += f'''<path d="M{n(x0 - 8)} {y - 11}L{n(x0 + 14)} {y - 18}H{n(mid - 6)}V{y + 18}H{n(x0 + 14)}L{n(x0 - 8)} {y + 11}Z" fill="url(#boot-amber)" stroke="{P['amber'][2]}" stroke-width="1.5" stroke-linejoin="round"/>'''
    for i in range(3):
        o += f'''<path d="M{n(x0 + 18 + i * 7)} {y - 17}V{y + 17}" stroke="{P['amber'][2]}" stroke-opacity=".55" stroke-width="2.4"/>'''
    o += f'<rect x="{n(mid - 6)}" y="{y - 13}" width="13" height="26" fill="url(#brassv)"/>'
    o += f'''<path d="M{n(x1 + 8)} {y - 11}L{n(x1 - 14)} {y - 20}H{n(mid + 7)}V{y + 20}H{n(x1 - 14)}L{n(x1 + 8)} {y + 11}Z" fill="url(#boot-teal)" stroke="{P['teal'][2]}" stroke-width="1.5" stroke-linejoin="round"/>'''
    o += f'<rect x="{n(mid + 7)}" y="{y - 20}" width="8" height="40" fill="url(#steelv)"/>'
    for i in range(3):
        o += f'''<path d="M{n(x1 - 18 - i * 7)} {y - 18}V{y + 18}" stroke="{P['teal'][2]}" stroke-opacity=".55" stroke-width="2.4"/>'''
    o += f'<g class="k"><circle cx="{n(mid)}" cy="{y}" r="58" fill="url(#halo-amber)" opacity=".7"/></g>'
    for C_, k, cl in ((a, 'amber', 'p'), (m, 'teal', 'p q'), (c, 'teal', 'p r')):
        o += f'<g fill="none" stroke-linecap="round"><path d="{C_.d}" pathLength="1000" class="{cl}" stroke="{P[k][3]}" stroke-width="30" stroke-opacity=".16"/><path d="{C_.d}" pathLength="1000" class="{cl}" stroke="{P[k][3]}" stroke-width="19" stroke-opacity=".34"/><path d="{C_.d}" pathLength="1000" class="{cl}" stroke="#fff" stroke-width="8"/></g>\n'
    return o + '</svg>\n'


# The other pictures


def screws(w, h, m=20, r=7):
    """One screw in each corner."""
    return ''.join((screw(x, y, r, a) for x, y, a in ((m, m, 30), (w - m, m, -20), (m, h - m, 70), (w - m, h - m, 15))))


def drive(P):
    """Card: the task control knob."""
    W, H = (400, 280)
    o = head(W, H, 'Drive ARTEX', 'A selector knob with the positions pause, resume, wake and extend, pointing at resume.', '', defs(P)) + panel(P, W, H, 18) + screws(W, H, 17, 6)
    x, y, r = (200, 168, 56)
    pos = [('PAUSE', -156, 'end'), ('RESUME', -112, 'end'), ('WAKE', -68, 'start'), ('EXTEND', -24, 'start')]
    for i, (t, a, an) in enumerate(pos):
        q = math.radians(a)
        lx, ly = (x + r * 1.62 * math.cos(q), y + r * 1.62 * math.sin(q))
        o += lamp(P, lx, ly, 'amber', 7, on=i == 1)
        tx, ty = (x + r * 2.02 * math.cos(q), y + r * 1.98 * math.sin(q))
        ty += 6
        o += text(t, tx, ty, 13.5, P['ink'] if i == 1 else P['ink2'], an, track=3, weight=2.1 if i == 1 else 1.8)
    return o + knob(P, x, y, r, -112, [p[1] for p in pos]) + text('TASK CONTROL', 200, 254, 10.5, P['ink3'], 'middle', track=8) + '</svg>\n'


def brain(P):
    """Card: four role jacks, all plugged in to one agent."""
    W, H = (400, 280)
    o = head(W, H, 'Be the brain', 'Four jacks named goals, planner, worker and main, each with a lit lamp. Teal cords are plugged into all four and gather into one bundle.', '', defs(P)) + panel(P, W, H, 18) + screws(W, H, 17, 6)
    xs = [68, 156, 244, 332]
    for x, t in zip(xs, ('GOALS', 'PLANNER', 'WORKER', 'MAIN')):
        o += text(t, x, 56, 12, P['ink'], 'middle', track=2, weight=1.7) + lamp(P, x, 80, 'amber', 7) + jack(x, 126, 19)
    o += f'<clipPath id="cl"><rect x="2.500" y="2.500" width="{W - 5}" height="{H - 5}" rx="16"/></clipPath><g clip-path="url(#cl)">'
    ends = [(182, 292), (194, 292), (206, 292), (218, 292)]
    for i in (0, 3, 1, 2):
        x = xs[i]
        ex, ey = ends[i]
        c = Cord([(x, 126), (x + (6 - i * 4), 196), (ex + (-34 if i < 2 else 34) * (1 if i in (0, 3) else 0.4), 206), (ex, ey)])
        o += cord(P, c, 'teal', 15, lift=0.7)
    o += '</g>'
    for x in xs:
        o += plugged(P, x, 126, 'teal', 14)
    return o + '</svg>\n'


def review(P):
    """Card: the seven artex_review checks on a paper strip."""
    W, H = (400, 280)
    o = head(W, H, 'Review the run', 'A paper strip printed with the seven checks of artex_review for a real task: six pass, one warns.', '', defs(P)) + panel(P, W, H, 18) + screws(W, H, 17, 6)
    px, pw = (74, 252)
    ink = '#24303f'
    o += f'<rect x="{px - 16}" y="24" width="{pw + 32}" height="16" rx="8" fill="#05080c"/><rect x="{px - 16}" y="24" width="{pw + 32}" height="16" rx="8" fill="none" stroke="url(#steeld)" stroke-width="3"/>'
    y1 = 256
    tear = ''.join((f'L{n(px + pw - i * 14)} {y1 - (7 if i % 2 else 0)}' for i in range(19)))
    d = f'M{px} 32H{px + pw}V{y1}{tear}Z'
    o += f'''<g fill="{P['shadow']}" fill-opacity=".09">''' + ''.join((f'<path d="{d}" transform="translate({3 + i} {4 + i * 2})"/>' for i in range(5))) + f'</g><path d="{d}" fill="url(#paper)"/><path d="M{px} 32H{px + pw}V46H{px}Z" fill="#000" fill-opacity=".16"/>'
    o += text('REVIEW · TASK 58', px + 18, 70, 12.5, ink, track=4, weight=1.9)
    for i, (t, v) in enumerate((('FACTS BACKED', 'WARN'), ('GOALS PROVEN', 'PASS'), ('INTENTS DONE', 'PASS'), ('FINDINGS', 'PASS'), ('ERRORS', 'PASS'), ('APPROVALS', 'PASS'), ('TOKENS', 'PASS'))):
        y = 97 + i * 22
        w = v == 'WARN'
        o += text(t, px + 18, y, 10, ink, track=2, weight=1.4)
        if w:
            o += f'<rect x="{px + pw - 66}" y="{y - 14.5}" width="52" height="19" rx="3" fill="#b45309"/>'
        o += text(v, px + pw - 40, y, 10, '#fff' if w else '#0a7a6c', 'middle', track=3, weight=1.9)
    return o + '</svg>\n'

TURNS = [('goals', 0.02, 8.24, 'SCOPE, LIMITS, GOAL'), ('goals', 8.26, 10.66, 'REPORT'), ('planner', 11.58, 23.68, 'FIND THE ASSET'), ('planner', 23.71, 27.5, 'SEND A WORKER'), ('planner', 27.53, 30.18, 'REPORT'), ('worker', 28.35, 42.72, 'READ THE PAGE'), ('worker', 42.73, 52.05, 'RECORD 2 FACTS'), ('worker', 52.07, 55.28, 'REPORT'), ('planner', 56.14, 62.27, 'PROVE THE GOAL'), ('planner', 62.28, 64.98, 'REPORT')]


def job(P):
    """Chart recorder strip of one real task (TURNS)."""
    W, H = (1280, 640)
    X0, X1, Y0, Y1 = (250, 1226, 138, 560)
    s = lambda t: X0 + 34 + t * (X1 - X0 - 60) / 70
    ink = '#24303f'
    dx = n(s(65) - s(0))
    css = '@keyframes s{0%{transform:translateX(0)}92%,to{transform:translateX(DXpx)}}.s{animation:s 14s linear infinite}@media(prefers-reduced-motion:reduce){.s{animation:none;transform:translateX(DXpx)}}'.replace('DX', dx)
    o = head(W, H, 'One real job, turn by turn', 'A chart recorder strip of one real task. Claude Code answered ten turns in 65 seconds: two for goals, three for the planner, three for the worker, then two more for the planner. The goal was proven 62 seconds after the task was created.', css, defs(P)) + panel(P, W, H) + screws(W, H, 24, 8)
    o += text('ONE REAL JOB', 60, 72, 22, P['ink'], track=6, weight=3) + text('CLAUDE CODE AS THE BRAIN · 10 TURNS · NONE REFUSED', 60, 102, 12, P['ink2'], track=4, weight=1.6)
    o += lamp(P, 1206, 64, 'teal', 9) + text('GOAL MET', 1180, 70, 13, P['ink'], 'end', track=4, weight=2)
    o += f'''<g fill="{P['shadow']}" fill-opacity=".1">''' + ''.join((f'<rect x="{X0 - i}" y="{Y0 + 4 + i * 2}" width="{X1 - X0 + 2 * i}" height="{Y1 - Y0}" rx="4"/>' for i in range(5))) + f'</g><rect x="{X0}" y="{Y0}" width="{X1 - X0}" height="{Y1 - Y0}" rx="3" fill="url(#paper)"/>'
    for i in range(41):
        x = X0 + 16 + i * (X1 - X0 - 32) / 40
        o += f'''<circle cx="{n(x)}" cy="{Y0 + 13}" r="4.600" fill="{P['panel1']}"/><circle cx="{n(x)}" cy="{Y1 - 13}" r="4.600" fill="{P['panel1']}"/>'''
    gt, gb = (Y0 + 28, Y1 - 28)
    o += f'<g stroke="#0f766e">' + ''.join((f'''<path d="M{n(s(t))} {gt}V{gb}" stroke-opacity="{('.34' if t % 10 == 0 else '.12')}"/>''' for t in range(0, 71, 2))) + ''.join((f'''<path d="M{X0} {n(gt + i * (gb - gt) / 12)}H{X1}" stroke-opacity="{('.34' if i % 4 == 0 else '.12')}"/>''' for i in range(13))) + '</g>\n'
    lh = (gb - gt) / 3
    for i, (k, c) in enumerate((('goals', 2), ('planner', 5), ('worker', 3))):
        y = gt + lh * i + lh / 2
        o += plate(P, 60, y - 35, 164, 70) + text(k.upper(), 80, y + 1, 15, P['ink'], track=4, weight=2.2) + text(f'{c} TURNS', 80, y + 22, 10.5, P['ink3'], track=3)
        o += lamp(P, 206, y - 18, 'amber', 5)
    num = 0
    up = {}
    for k, a, b, t in TURNS:
        num += 1
        i = ('goals', 'planner', 'worker').index(k)
        y = gt + lh * i + lh / 2
        x, x2 = (s(a), s(b))
        u = up[k] = not up.get(k, False)
        o += f'<rect x="{n(x + 1)}" y="{n(y - 19)}" width="{n(x2 - x - 2)}" height="38" rx="5" fill="#0f766e"/><rect x="{n(x + 1)}" y="{n(y - 19)}" width="{n(x2 - x - 2)}" height="12" rx="5" fill="#fff" fill-opacity=".14"/>'
        o += text(str(num), (x + x2) / 2, y + 6.5, 13, '#fff', 'middle', weight=2.1) + (text(t, x2 - 6, y + 43, 12, ink, 'end', track=1, weight=1.7) if num == 9 else text(t, x + (9 if num == 10 else 2), y - 30 if u else y + 43, 12, ink, track=1, weight=1.7))
    x = s(62.27)
    o += f'<path d="M{n(x)} {gt}V{gb}" stroke="#b45309" stroke-width="2.500"/>'
    tx = '62 S'
    o += f'<path d="M{n(x)} {gb - 62}h88l-12 17l12 17h-88Z" fill="#b45309"/>' + text(tx, x + 14, gb - 38, 13, '#fff', track=3, weight=2.1)
    for t in range(0, 71, 10):
        o += text(str(t), s(t), Y1 + 27, 13, P['ink2'], 'middle', weight=1.8)
    o += text('SECONDS SINCE THE TASK WAS CREATED', X1, Y1 + 54, 10.5, P['ink3'], 'end', track=4) + text("EACH BAR: FROM ARTEX'S CALL TO THE AGENT'S ANSWER", X0, Y1 + 54, 10.5, P['ink3'], track=4)
    o += f'<g class="s"><path d="M{n(s(0))} {gt - 6}V{gb + 6}" stroke="#c2410c" stroke-width="2" stroke-opacity=".75"/><path d="M{n(s(0) - 9)} {gt - 20}h18l-9 14Z" fill="#c2410c"/></g>'
    return o + '</svg>\n'

FLOW = '@keyframes a{0%{stroke-dashoffset:0;opacity:0}4%{opacity:1}24%{opacity:1}28%,to{stroke-dashoffset:-1060;opacity:0}}@keyframes b{0%,30%{stroke-dashoffset:-1060;opacity:0}34%{opacity:1}54%{opacity:1}58%,to{stroke-dashoffset:0;opacity:0}}.p{stroke-dasharray:60 1200;animation:a 6s linear infinite}.q{animation-name:b}@media(prefers-reduced-motion:reduce){.p{display:none}}'


def wiring(P):
    """What is connected to what."""
    W, H = (1280, 840)
    T = lambda s, x, y, z=13, c='ink2', a='start', tr=2, w=None: text(s, x, y, z, P[c], a, track=tr, weight=w or z * 0.135)
    o = head(W, H, 'How artex-mcp is wired', "Agents (Claude Code, Codex, Hermes) connect to artex-mcp's MCP port, 8795, on loopback, each with its own token. ARTEX sends its model calls to the model port, 8790, which is never published. Inside, a broker holds turns, leases and routes, and a turn log keeps metadata only. artex-mcp also calls ARTEX's REST API as the user artex-mcp, reads ARTEX's Postgres read-only, and sends turns no agent serves to one upstream provider. ARTEX is unmodified and runs every tool call itself.", FLOW, defs(P)) + panel(P, W, H) + screws(W, H, 24, 8)
    o += plate(P, 56, 150, 238, 352, 10) + T('AGENTS', 78, 190, 18, 'ink', tr=6) + T('ONE TOKEN EACH', 78, 214, 11, 'ink3', tr=3)
    ay = [270, 350, 430]
    for y, t in zip(ay, ('CLAUDE CODE', 'CODEX', 'HERMES')):
        o += lamp(P, 88, y, 'teal', 7) + T(t, 110, y + 6, 12.5, 'ink') + jack(262, y, 15)
    o += plate(P, 432, 76, 424, 518, 14) + T('artex-mcp', 456, 122, 25, 'ink', tr=2, w=3.4) + T('ONE BINARY', 832, 108, 11, 'ink3', 'end', 3) + T('TWO PORTS', 832, 126, 11, 'ink3', 'end', 3)

    def port(x, k, t, num, l1, l2, l3):
        a = P[k]
        return f'<rect x="{x}" y="154" width="182" height="196" rx="9" fill="{a[0]}" fill-opacity=".13" stroke="{a[0]}" stroke-width="2"/>' + T(t, x + 18, 188, 14, 'ink', tr=3, w=2.2) + T(num, x + 18, 220, 18, 'ink', w=2.6) + T(l1, x + 18, 258, 11.5, tr=1) + T(l2, x + 18, 282, 11.5, tr=1) + T(l3, x + 18, 324, 11.5, 'ink3', tr=1)
    o += port(452, 'teal', 'MCP PORT', ':8795', 'TOOLS, PROMPTS', 'STATUS PAGE', 'LOOPBACK ONLY') + port(654, 'amber', 'MODEL PORT', ':8790', 'OPENAI-', 'COMPATIBLE', 'NEVER PUBLISHED')
    o += f'''<path d="M543 350V378M745 350V378" stroke="{P['ink3']}" stroke-width="4"/>'''
    o += f'''<rect x="452" y="378" width="384" height="86" rx="9" fill="{P['panel1']}" fill-opacity=".55" stroke="{P['ink3']}" stroke-width="2"/>''' + T('BROKER', 644, 414, 17, 'ink', 'middle', 6) + T('TURNS · LEASES · ROUTES', 644, 442, 12, a='middle', tr=2)
    o += f'''<rect x="452" y="484" width="384" height="86" rx="9" fill="none" stroke="{P['ink3']}" stroke-width="2" stroke-dasharray="7 6"/>''' + T('TURN LOG', 644, 520, 14, 'ink', 'middle', 4) + T('METADATA ONLY, NEVER TEXT', 644, 547, 12, 'ink3', 'middle', 1)
    o += plate(P, 998, 76, 226, 518, 10) + T('ARTEX', 1070, 122, 22, 'ink', tr=6) + T('PANEL :8787', 1070, 148, 11, 'ink3')
    for i, t in enumerate(('GOALS', 'PLANNER', 'WORKER', 'MAIN AGENT')):
        o += lamp(P, 1080, 190 + i * 34, 'amber', 6) + T(t, 1102, 196 + i * 34, 12)
    for i, t in enumerate(('RUNS EVERY', 'TOOL CALL', 'ITSELF: SCOPE,', 'SANDBOX,', 'APPROVALS')):
        o += T(t, 1070, 366 + i * 24, 11.5, 'ink' if i < 2 else 'ink2', tr=1)
    o += T('UNMODIFIED', 1070, 566, 11.5, 'ink3', tr=3)
    o += plate(P, 432, 692, 300, 96, 10) + T('UPSTREAM', 500, 732, 15, 'ink', tr=4) + T('ONE PROVIDER', 500, 758, 11.5, 'ink3', tr=2) + lamp(P, 704, 726, 'blue', 7)
    o += plate(P, 924, 692, 300, 96, 10) + T('POSTGRES', 992, 732, 15, 'ink', tr=4) + T('6 READ-ONLY VIEWS', 992, 758, 11.5, 'ink3', tr=1)
    ends = [222, 250, 278]
    cs = []
    for y, e in zip(ay, ends):
        c = Cord([(262, y), (330, y + 46), (370, e + 50), (452, e)])
        cs.append(c)
        o += cord(P, c, 'teal', 16, lift=0.7) + plugged(P, 262, y, 'teal', 12) + plugged(P, 452, e, 'teal', 10)
    am = Cord([(1030, 230), (980, 306), (900, 300), (836, 240)])
    o += jack(1030, 230, 15) + cord(P, am, 'amber', 18, lift=0.7) + plugged(P, 1030, 230, 'amber', 13) + plugged(P, 836, 240, 'amber', 12)
    g = Cord([(856, 420), (910, 466), (970, 468), (1030, 420)])
    o += cord(P, g, 'grey', 13, lift=0.6) + plugged(P, 856, 420, 'grey', 10) + plugged(P, 1030, 420, 'grey', 10)
    b = Cord([(590, 594), (596, 640), (462, 630), (466, 740)])
    o += cord(P, b, 'blue', 16, lift=0.6) + plugged(P, 590, 594, 'blue', 11) + plugged(P, 466, 740, 'blue', 12)
    r = Cord([(790, 594), (800, 690), (880, 780), (958, 740)])
    o += cord(P, r, 'grey', 10, lift=0.5) + plugged(P, 790, 594, 'grey', 9) + plugged(P, 958, 740, 'grey', 10)
    o += T('MCP', 363, 196, 13, 'ink', 'middle', 3) + T('OVER HTTP', 363, 218, 11, a='middle', tr=1)
    o += T('MODEL CALLS', 927, 196, 12.5, 'ink', 'middle', 1) + T('X-Artex-Session', 927, 218, 11, a='middle', tr=0)
    o += T('REST API', 927, 398, 12.5, 'ink', 'middle', 1) + T('AS ITS OWN USER', 927, 502, 10.5, a='middle', tr=0)
    o += T('TURNS NO', 628, 644, 12, 'ink', tr=1) + T('AGENT SERVES', 628, 667, 12, 'ink', tr=1) + T('SQL', 872, 668, 12.5, 'ink', 'middle', 2)
    o += plate(P, 56, 592, 300, 196, 10) + T('ON THE LINE', 78, 628, 14, 'ink', tr=4)
    for i, (k, t) in enumerate((('amber', 'ARTEX ASKS'), ('teal', 'AN AGENT ANSWERS'), ('blue', 'FALLBACK ANSWERS'))):
        o += lamp(P, 92, 662 + i * 42, k, 7) + T(t, 116, 668 + i * 42, 12.5, tr=1)
    o += pulse(P, am, 'amber', 'p', 18) + pulse(P, cs[0], 'teal', 'p q', 16)
    return o + '</svg>\n'


def routing(P):
    """Where one model call goes."""
    W, H = (1280, 760)
    T = lambda s, x, y, z=13, c='ink2', a='start', tr=2, w=None: text(s, x, y, z, P[c], a, track=tr, weight=w or z * 0.135)
    o = head(W, H, 'Where one model call goes', 'A call from ARTEX reaches the route switch. Set to agent, the turn is queued, claimed and answered by your agent. If no agent is attached, or none claims the turn within 120 seconds, a second switch, on_absent, decides: fail (the default) gives ARTEX an error, upstream sends the turn to the upstream provider, wait keeps it in the queue. Set to upstream, the route switch sends the call straight to the upstream provider.', FLOW.replace('6s', '7s'), defs(P)) + panel(P, W, H) + screws(W, H, 24, 8)
    o += plate(P, 56, 300, 214, 150, 10) + T('ARTEX', 78, 342, 20, 'ink', tr=6) + T('ONE MODEL CALL', 78, 370, 11.5, 'ink2', tr=1) + lamp(P, 88, 414, 'amber', 8)
    kx, ky = (420, 375)
    st = lambda x, y, t, l, k, w=196, d=24: plate(P, x, y, w, 104, 10) + T(t, x + d, y + 44, 15, 'ink', tr=2) + T(l, x + d, y + 76, 12.5, 'ink2', tr=0) + lamp(P, x + w - 22, y + 22, k, 6)
    c1 = Cord([(244, 414), (280, 480), (300, 400), (kx - 40, ky)])
    ca = Cord([(kx + 20, ky - 40), (452, 250), (430, 132), (516, 132)])
    o += st(516, 80, 'QUEUED', 'brain_next', 'teal') + st(772, 80, 'CLAIMED', 'brain_claim', 'teal') + st(1028, 80, 'ANSWERED', 'brain_reply', 'teal')
    o += cord(P, ca, 'teal', 18, lift=0.7) + plugged(P, 516, 132, 'teal', 12)
    for x in (712, 968):
        c = Cord([(x, 132), (x + 16, 160), (x + 44, 160), (x + 60, 132)])
        o += cord(P, c, 'teal', 18, lift=0.5) + plugged(P, x, 132, 'teal', 11) + plugged(P, x + 60, 132, 'teal', 11)
    cb = Cord([(kx + 20, ky + 40), (452, 520), (470, 690), (1036, 678)])
    o += plate(P, 1010, 598, 214, 104, 10) + T('UPSTREAM', 1066, 642, 15, 'ink', tr=2) + T('ANSWERS', 1066, 674, 12.5, 'ink2', tr=1) + lamp(P, 1202, 620, 'blue', 6) + cord(P, cb, 'blue', 18, lift=0.7)
    ax, ay = (762, 440)
    o += plate(P, 560, 288, 424, 262, 12) + T('ON ABSENT', 582, 326, 16, 'ink', tr=4) + T('NO AGENT THERE, OR', 962, 316, 10.5, 'ink3', 'end', 0) + T('NO CLAIM IN 120 S', 962, 334, 10.5, 'ink3', 'end', 0)
    lead = Cord([(650, 184), (650, 214), (704, 226), (704, 288)])
    o += cord(P, lead, 'grey', 12, lift=0.5) + plugged(P, 650, 184, 'grey', 9) + plugged(P, 704, 288, 'grey', 9)
    f = Cord([(958, 404), (1000, 360), (1010, 410), (1036, 410)])
    u = Cord([(958, 492), (1010, 520), (950, 622), (1036, 622)])
    o += plate(P, 1010, 358, 214, 104, 10) + T('ERROR', 1066, 398, 16, 'ink', tr=3) + T('ARTEX RETRIES', 1066, 430, 11.5, 'ink2', tr=0) + lamp(P, 1200, 382, 'amber', 6)
    wt = Cord([(582, 440), (500, 440), (520, 240), (580, 184)])
    o += cord(P, wt, 'teal', 12, lift=0.5) + plugged(P, 582, 440, 'teal', 9) + plugged(P, 580, 184, 'teal', 9)
    o += cord(P, f, 'amber', 14, lift=0.6) + cord(P, u, 'blue', 14, lift=0.6)
    for x, y, k in ((958, 404, 'amber'), (1036, 410, 'amber'), (958, 492, 'blue'), (1036, 622, 'blue'), (1036, 678, 'blue')):
        o += plugged(P, x, y, k, 11)
    o += knob(P, ax, ay, 42, -28, [-28, 28, 180]) + T('FAIL', 838, 410, 14, 'ink', tr=3, w=2.1) + T('DEFAULT', 838, 428, 9.5, 'ink3', tr=1) + T('UPSTREAM', 838, 498, 13) + T('WAIT', 698, 446, 13, a='end')
    o += cord(P, c1, 'amber', 18, lift=0.7) + plugged(P, 244, 414, 'amber', 12)
    o += knob(P, kx, ky, 58, -62, [-62, 62]) + T('ROUTE', 330, 222, 16, 'ink', 'middle', 4) + T('AGENT', 402, 286, 13, 'ink', 'end', 2) + T('UPSTREAM', 408, 486, 13, 'ink2', 'end', 2)
    o += pulse(P, c1, 'amber', 'p', 18) + pulse(P, Cord(ca.p[::-1]), 'teal', 'p q', 18)
    return o + '</svg>\n'


def chapter(P, num, title, key, wave):
    """Divider: a cord running under an engraved plate."""
    W, H = (1280, 104)
    o = head(W, H, title, 'Chapter divider: a patch cord running under an engraved plate.', '', defs(P))
    w = width(title, 20, 9) + 128
    x0 = (W - w) / 2
    a, b, c, d = wave
    C = Cord([(-20, 52 + a), (160, 52 + b), (300, 52 + c), (x0, 52), (x0 + w * 0.3, 52), (x0 + w * 0.7, 52), (x0 + w, 52), (980, 52 + d), (1120, 52 - b), (1300, 52 - a)])
    o += cord(P, C, key, 16, lift=0.45) + plate(P, x0, 18, w, 68, 10) + f'''<rect x="{n(x0 + 3)}" y="21" width="{n(w - 6)}" height="62" rx="8" fill="none" stroke="{P['edge']}" stroke-opacity=".8"/>'''
    o += screw(int(x0 + 20), 52, 6, 30) + screw(int(x0 + w - 20), 52, 6, -40) + lamp(P, x0 + 50, 52, key, 6) + text(title, x0 + 76, 62, 20, P['ink'], track=9, weight=2.8)
    return o + '</svg>\n'


def closing(P):
    """Both cords, unplugged."""
    W, H = (1280, 240)
    o = head(W, H, 'Call complete', 'The amber and the teal cord hang unplugged side by side, lamps dark.', '', defs(P)) + panel(P, W, H) + screws(W, H, 24, 8)
    a = Cord([(-10, 60), (180, 40), (210, 190), (380, 150), (440, 136), (470, 120), (520, 120)])
    b = Cord([(1290, 60), (1100, 40), (1070, 190), (900, 150), (840, 136), (810, 120), (760, 120)])
    o += f'<clipPath id="cl"><rect x="2" y="2" width="{W - 4}" height="{H - 4}" rx="24"/></clipPath><g clip-path="url(#cl)">' + cord(P, a, 'amber', 22, lift=0.8) + cord(P, b, 'teal', 22, lift=0.8) + '</g>' + sideplug(P, 518, 120, 'amber', 0, 1) + sideplug(P, 762, 120, 'teal', 180, 1)
    return o + text('CALL COMPLETE', 640, 204, 14, P['ink2'], 'middle', track=10, weight=2) + '</svg>\n'

PICTURES = {'hero': hero, 'drive': drive, 'brain': brain, 'review': review, 'job': job, 'wiring': wiring, 'routing': routing, 'closing': closing, 'chapter-1': lambda P: chapter(P, 1, 'THE IDEA', 'amber', (18, -34, 40, -40)), 'chapter-2': lambda P: chapter(P, 2, 'GET IT RUNNING', 'teal', (-22, 30, -38, 36)), 'chapter-3': lambda P: chapter(P, 3, 'USE IT', 'blue', (10, 40, -30, -44)), 'chapter-4': lambda P: chapter(P, 4, 'LOOK IT UP', 'grey', (-14, -40, 34, 40))}


def main(names):
    unknown = set(names) - set(PICTURES)
    if unknown:
        sys.exit(f"unknown picture: {', '.join(sorted(unknown))}; choose from {', '.join(PICTURES)}")
    here = pathlib.Path(__file__).parent
    for name in names or PICTURES:
        for palette in (NIGHT, DAY):
            (here / f"{name}-{palette['name']}.svg").write_text(PICTURES[name](palette), encoding="utf-8")


if __name__ == "__main__":
    main(sys.argv[1:])
