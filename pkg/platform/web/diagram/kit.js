/* Adapted directly from the user's Excalidraw kit. Rough.js 4.6.6, seeded SVG drawing. */
(function () {
  "use strict";
  var NS = "http://www.w3.org/2000/svg";

  function fixVars(node) {
    var paths = node.tagName === "path" ? [node] : node.querySelectorAll("path");
    paths.forEach(function (p) {
      ["stroke", "fill"].forEach(function (a) {
        var v = p.getAttribute(a);
        if (v && v.indexOf("var(") === 0) { p.style[a] = v; p.removeAttribute(a); }
      });
    });
  }

  function text(svg, x, y, str, cls, anchor) {
    var t = document.createElementNS(NS, "text");
    t.setAttribute("x", x); t.setAttribute("y", y);
    t.setAttribute("class", cls);
    t.setAttribute("text-anchor", anchor || "middle");
    t.textContent = str;
    svg.appendChild(t);
    return t;
  }

  function draw(svg, spec) {
    if (typeof rough === "undefined") throw new Error("Local Rough.js asset is required.");
    svg.querySelectorAll("[data-drawing]").forEach(function (n) { n.remove(); });
    svg.setAttribute("viewBox", "0 0 " + spec.w + " " + spec.h);
    var layer = document.createElementNS(NS, "g");
    layer.setAttribute("data-drawing", "true");
    svg.appendChild(layer);
    var rc = rough.svg(svg);
    var seed = spec.seed || 11;
    var labels = [];
    function o(extra) {
      return Object.assign({ roughness: 1.2, bowing: 1.1, strokeWidth: 1.6, stroke: "var(--ink)", seed: seed++ }, extra || {});
    }
    function add(n) { fixVars(n); layer.appendChild(n); }

    (spec.frames || []).forEach(function (f) {
      var frame = rc.rectangle(f.x, f.y, f.w, f.h, o({ stroke: "var(--muted)", strokeWidth: 1.2, strokeLineDash: [9, 7], roughness: 0.7 }));
      frame.setAttribute("data-frame", f.id || f.label);
      add(frame);
      text(layer, f.labelX || f.x + 18, f.labelY || f.y + 32, f.label, "sk-frame", "start");
    });

    // Routed edges live behind nodes; opaque label plates are placed last.
    (spec.edges || []).forEach(function (e, index) {
      var opts = o({ strokeWidth: 1.5, roughness: 0.9 });
      if (e.dash) opts.strokeLineDash = [6, 6];
      var path = rc.linearPath(e.pts, opts);
      path.setAttribute("data-edge", e.id || index);
      add(path);
      var a = e.pts[e.pts.length - 2], b = e.pts[e.pts.length - 1];
      var ang = Math.atan2(b[1] - a[1], b[0] - a[0]);
      if (e.arrow !== false) [0.45, -0.45].forEach(function (d) {
        add(rc.line(b[0], b[1], b[0] - 13 * Math.cos(ang + d), b[1] - 13 * Math.sin(ang + d), o({ strokeWidth: 1.5, roughness: 0.6 })));
      });
      if (e.label) labels.push(e);
    });

    (spec.nodes || []).forEach(function (n, index) {
      var fill = "var(--f-" + (n.c || "gray") + ")";
      var opts = o({ fill: fill, fillStyle: "solid" });
      if (n.dash) opts.strokeLineDash = [7, 6];
      var shape = n.shape === "ellipse" ? rc.ellipse(n.x + n.w / 2, n.y + n.h / 2, n.w, n.h, opts) : rc.rectangle(n.x, n.y, n.w, n.h, opts);
      shape.setAttribute("data-node", n.id || index);
      add(shape);
      var lines = n.label;
      var cx = n.x + n.w / 2;
      var lineHeight = n.lineHeight || spec.lineHeight || 34;
      var startY = n.y + n.h / 2 - (lines.length - 1) * lineHeight / 2 + 7;
      lines.forEach(function (l, i) {
        var cls = i === 0 ? (n.mono ? "sk-mono" : "sk-title") : "sk-sub";
        var label = text(layer, cx, startY + i * lineHeight, l, cls);
        label.setAttribute("data-label-for", n.id || index);
      });
    });

    labels.forEach(function (e) {
      var label = text(layer, e.lx, e.ly, e.label, "sk-edge", e.anchor || "middle");
      var bounds = label.getBBox();
      var plate = document.createElementNS(NS, "rect");
      plate.setAttribute("x", bounds.x - 7); plate.setAttribute("y", bounds.y - 4);
      plate.setAttribute("width", bounds.width + 14); plate.setAttribute("height", bounds.height + 8);
      plate.setAttribute("rx", "4"); plate.setAttribute("class", "sk-edge-bg");
      layer.insertBefore(plate, label);
    });
    (spec.notes || []).forEach(function (n) { text(layer, n.x, n.y, n.t, n.cls || "sk-sub", n.anchor || "start"); });
    (spec.legend || []).forEach(function (l, i) {
      var x = spec.legendX + i * (spec.legendSpacing || 230), y = spec.legendY;
      add(rc.rectangle(x, y, 22, 18, o({ fill: "var(--f-" + l.c + ")", fillStyle: "solid", roughness: 0.8 })));
      text(layer, x + 34, y + 15, l.t, "sk-sub", "start");
    });
  }
  window.draw = draw;
})();
