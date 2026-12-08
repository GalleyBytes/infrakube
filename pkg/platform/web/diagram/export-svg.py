#!/usr/bin/env python3
"""Outline rendered glyphs so the overview SVG needs no CSS, fonts, or scripts."""
import json
import sys
import xml.etree.ElementTree as ET
from pathlib import Path

from fontTools.pens.svgPathPen import SVGPathPen
from fontTools.ttLib import TTFont
from fontTools.varLib.instancer import instantiateVariableFont

NS = "http://www.w3.org/2000/svg"
ET.register_namespace("", NS)
payload = json.load(sys.stdin)
root = ET.fromstring(payload["svg"])
assets = Path(__file__).parent / "assets"
fonts = {}
outlines = {}
definitions = ET.Element(f"{{{NS}}}defs")
root.insert(0, definitions)


def font_for(family, weight):
    weight = int(weight)
    if "Shantell Sans" in family:
        filename = "ShantellSans.ttf"
    elif "JetBrains Mono" in family:
        filename = "JetBrainsMono.ttf"
    else:
        filename = "AtkinsonHyperlegible-Bold.ttf" if weight >= 600 else "AtkinsonHyperlegible-Regular.ttf"
    key = (filename, weight)
    if key not in fonts:
        font = TTFont(assets / filename)
        if "fvar" in font:
            axis = {item.axisTag: item.defaultValue for item in font["fvar"].axes}
            if "wght" in axis:
                axis["wght"] = weight
            font = instantiateVariableFont(font, axis)
        fonts[key] = font
    return fonts[key]


for parent in list(root.iter()):
    for element in list(parent):
        key = element.get("data-outline")
        if key is None:
            continue
        record = payload["characters"][int(key)]
        font = font_for(record["family"], record["weight"])
        glyphs = font.getGlyphSet()
        cmap = font.getBestCmap()
        scale = record["size"] / font["head"].unitsPerEm
        group = ET.Element(f"{{{NS}}}g", {"aria-label": record["text"], "fill": element.get("fill", "#1d2230")})
        ET.SubElement(group, f"{{{NS}}}title").text = record["text"]
        for char, (x, y) in zip(record["text"], record["positions"]):
            glyph_name = cmap.get(ord(char), ".notdef")
            glyph_key = (record["family"], record["weight"], glyph_name)
            if glyph_key not in outlines:
                pen = SVGPathPen(glyphs)
                glyphs[glyph_name].draw(pen)
                commands = pen.getCommands()
                identifier = f"glyph-{len(outlines)}" if commands else ""
                outlines[glyph_key] = identifier
                if commands:
                    ET.SubElement(definitions, f"{{{NS}}}path", {"id": identifier, "d": commands})
            if outlines[glyph_key]:
                ET.SubElement(group, f"{{{NS}}}use", {
                    "href": "#" + outlines[glyph_key],
                    "transform": f"translate({x:.5f} {y:.5f}) scale({scale:.8f} {-scale:.8f})",
                })
        parent.insert(list(parent).index(element), group)
        parent.remove(element)

for element in root.iter():
    for attribute in list(element.attrib):
        if attribute.startswith("data-"):
            del element.attrib[attribute]
root.set("aria-label", "Infrakube component architecture. Text is outlined for portable offline rendering; accessible titles are retained.")
print('<?xml version="1.0" encoding="UTF-8"?>')
print('<!-- Rough.js 4.6.6 MIT; outlined font glyphs under SIL OFL 1.1. License notices: pkg/platform/web/diagram/assets/. -->')
print(ET.tostring(root, encoding="unicode"))
