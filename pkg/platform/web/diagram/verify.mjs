#!/usr/bin/env node
// Read-only browser proof against an ephemeral local asset server; no platform APIs.
import assert from "node:assert/strict";
import { createServer } from "node:http";
import { readFile, mkdir, writeFile } from "node:fs/promises";
import { createRequire } from "node:module";
import { spawnSync } from "node:child_process";
import path from "node:path";
import { fileURLToPath } from "node:url";

const directory = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(directory, "../../../..");
const require = createRequire(import.meta.url);
let chromium;
for (const location of [
  process.env.PLAYWRIGHT_MODULE_PATH,
  path.join(root, "test/e2e/platform/node_modules/playwright"),
].filter(Boolean)) {
  try { ({ chromium } = require(location)); break; } catch { /* Try the existing local installation next. */ }
}
assert(chromium, "An existing Playwright installation is required.");
const csp = "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self' data:; connect-src 'none'; base-uri 'none'; form-action 'none'";
const mime = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".ttf": "font/ttf", ".svg": "image/svg+xml" };
const server = createServer(async (request, response) => {
  const url = new URL(request.url, "http://localhost");
  if (!url.pathname.startsWith("/diagram/")) { response.writeHead(404).end(); return; }
  const relative = decodeURIComponent(url.pathname.slice("/diagram/".length)) || "index.html";
  const filename = path.resolve(directory, relative);
  if (!filename.startsWith(directory + path.sep)) { response.writeHead(403).end(); return; }
  try {
    const body = await readFile(filename);
    response.writeHead(200, {
      "Content-Type": mime[path.extname(filename)] || "text/plain",
      "Content-Security-Policy": csp,
      "X-Content-Type-Options": "nosniff",
    }).end(body);
  } catch { response.writeHead(404).end(); }
});
await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
const origin = `http://127.0.0.1:${server.address().port}`;
let browser;
try {
  browser = await chromium.launch({ headless: true });
  const context = await browser.newContext({ viewport: { width: 1440, height: 1100 }, colorScheme: "light", reducedMotion: "reduce" });
  const page = await context.newPage();
  const errors = [];
  const external = [];
  page.on("pageerror", (error) => errors.push(error.message));
  page.on("console", (message) => { if (message.type() === "error") errors.push(message.text()); });
  page.on("response", (response) => { if (response.status() >= 400) errors.push(`${response.status()} ${response.url()}`); });
  await context.route("**/*", (route) => {
    if (new URL(route.request().url()).origin !== origin) {
      external.push(route.request().url());
      return route.abort();
    }
    return route.continue();
  });
  assert((await page.goto(`${origin}/diagram/index.html`)).ok());
  await page.waitForSelector('html[data-rendered="true"]');
  await page.evaluate(() => document.fonts.ready);
  const architecture = await page.evaluate(() => ({
    text: document.body.innerText,
    spec: window.diagramSpecs.overview,
  }));
  assert.doesNotMatch(architecture.text,
    /\bk3d\b|localhost|127\.0\.0\.1|infrakube-(?:lab|catalog|search|argocd)|:\d{4,5}|\/Users\/|\/home\/|Keycloak|Redis|workstation|borrowed/i,
    "User-facing architecture must not describe a particular deployment");
  assert(architecture.spec.nodes.every((node) => node.label.length <= 2 && node.label.every((line) => line.length <= 26)),
    "Component boxes must stay concise; explanations belong outside the diagram");
  for (const [from, to] of [["clients", "api"], ["clients", "identity"], ["api", "identity"],
    ["api", "database"], ["controller", "database"], ["controller", "controller-sa"],
    ["controller-sa", "controller-rbac"], ["controller-rbac", "kubernetes"],
    ["controller-sa", "kubernetes"], ["kubernetes", "stacks"], ["kubernetes", "workers"],
    ["workers", "worker-sa"], ["worker-sa", "worker-rbac"], ["worker-rbac", "kubernetes"],
    ["worker-sa", "kubernetes"], ["kubernetes", "managed"], ["kubernetes", "secrets"],
    ["secrets", "workers"], ["catalog", "workers"], ["worker-sa", "provider-identity"],
    ["provider-identity", "infrastructure"], ["workers", "database"], ["workers", "state"], ["workers", "infrastructure"]]) {
    assert(architecture.spec.edges.some((edge) => edge.from === from && edge.to === to),
      `Missing directed architecture connection: ${from} -> ${to}`);
  }
  const cluster = architecture.spec.frames.find((frame) => frame.id === "cluster");
  assert(cluster, "Show an explicit Kubernetes cluster boundary");
  for (const id of ["api", "controller", "controller-sa", "controller-rbac", "worker-sa",
    "worker-rbac", "kubernetes", "stacks", "managed", "workers", "secrets", "catalog", "state"]) {
    const node = architecture.spec.nodes.find((entry) => entry.id === id);
    assert(node && node.x > cluster.x && node.y > cluster.y &&
      node.x + node.w < cluster.x + cluster.w && node.y + node.h < cluster.y + cluster.h,
    `${id} must be inside the Kubernetes cluster boundary`);
  }
  assert(architecture.spec.edges.find((edge) => edge.id === "federation").dash,
    "Deployment-configured cloud federation must not look like automatic product wiring");
  function onBoundary(point, node) {
    return ((point[0] === node.x || point[0] === node.x + node.w) && point[1] >= node.y && point[1] <= node.y + node.h) ||
      ((point[1] === node.y || point[1] === node.y + node.h) && point[0] >= node.x && point[0] <= node.x + node.w);
  }
  for (const edge of architecture.spec.edges) {
    const from = architecture.spec.nodes.find((node) => node.id === edge.from);
    const to = architecture.spec.nodes.find((node) => node.id === edge.to);
    assert(from && to && onBoundary(edge.pts[0], from) && onBoundary(edge.pts.at(-1), to),
      `Connector must attach to its named components: ${edge.id}`);
  }
  const inspect = async () => page.evaluate(() => {
    const issues = [];
    function intersectsSegment(a, b, rect) {
      if (a[0] === b[0]) return a[0] > rect.x + 3 && a[0] < rect.x + rect.w - 3 && Math.max(a[1], b[1]) > rect.y + 3 && Math.min(a[1], b[1]) < rect.y + rect.h - 3;
      if (a[1] === b[1]) return a[1] > rect.y + 3 && a[1] < rect.y + rect.h - 3 && Math.max(a[0], b[0]) > rect.x + 3 && Math.min(a[0], b[0]) < rect.x + rect.w - 3;
      return true;
    }
    function overlaps(a, b, padding = 0) {
      return a.x < b.x + b.w + padding && a.x + a.w + padding > b.x && a.y < b.y + b.h + padding && a.y + a.h + padding > b.y;
    }
    for (const [id, spec] of Object.entries(window.diagramSpecs)) {
      const svg = document.getElementById(id);
      for (const node of spec.nodes) {
        const labels = svg.querySelectorAll(`[data-label-for="${node.id}"]`);
        for (const label of labels) {
          const box = label.getBBox();
          if (box.x < node.x + 7 || box.x + box.width > node.x + node.w - 7 || box.y < node.y + 5 || box.y + box.height > node.y + node.h - 5) issues.push(`${id}: label outside ${node.id}: ${label.textContent}`);
        }
      }
      for (let i = 0; i < spec.nodes.length; i++) {
        for (let j = i + 1; j < spec.nodes.length; j++) if (overlaps(spec.nodes[i], spec.nodes[j], 8)) issues.push(`${id}: overlapping nodes`);
      }
      for (const edge of spec.edges) {
        for (let i = 1; i < edge.pts.length; i++) {
          for (const node of spec.nodes) if (intersectsSegment(edge.pts[i - 1], edge.pts[i], node)) issues.push(`${id}: connector enters ${node.id}`);
        }
      }
      for (const label of svg.querySelectorAll("text")) {
        const box = label.getBBox();
        if (box.x < 0 || box.y < 0 || box.x + box.width > spec.w || box.y + box.height > spec.h) issues.push(`${id}: text outside viewBox: ${label.textContent}`);
      }
      const texts = [...svg.querySelectorAll("text")].map((label) => {
        const box = label.getBBox();
        return { x: box.x, y: box.y, w: box.width, h: box.height, text: label.textContent };
      });
      for (const edge of spec.edges) {
        for (let i = 1; i < edge.pts.length; i++) {
          for (const text of texts) if (intersectsSegment(edge.pts[i - 1], edge.pts[i], text)) issues.push(`${id}: connector crosses label: ${text.text}`);
        }
      }
      for (let i = 0; i < texts.length; i++) {
        for (let j = i + 1; j < texts.length; j++) if (overlaps(texts[i], texts[j], 2)) issues.push(`${id}: text overlap: ${texts[i].text} / ${texts[j].text}`);
      }
    }
    if (document.documentElement.scrollWidth > window.innerWidth) issues.push("Page overflows horizontally");
    if (document.fonts.status !== "loaded") issues.push("Fonts not loaded");
    return issues;
  });
  let issues = await inspect();
  if (issues.length) {
    console.log(issues.join("\n"));
    console.log(await page.locator("#overview text").evaluateAll((texts) => texts.slice(2, 8).map((text) => {
      const { x, y, width, height } = text.getBBox();
      return { text: text.textContent, box: { x, y, width, height }, font: getComputedStyle(text).font };
    })));
  }
  assert.deepEqual(issues, [], "Diagram geometry must be readable.");
  const screenshots = path.join(root, ".local/platform/screenshots");
  await mkdir(screenshots, { recursive: true, mode: 0o700 });
  await page.screenshot({ path: path.join(screenshots, "architecture.png"), fullPage: true });

  if (process.argv.includes("--export")) {
    const payload = await page.evaluate(() => {
      const original = document.getElementById("overview");
      const svg = original.cloneNode(true);
      const originals = [...original.querySelectorAll("*")];
      const clones = [...svg.querySelectorAll("*")];
      const characters = [];
      originals.forEach((element, index) => {
        const clone = clones[index];
        const style = getComputedStyle(element);
        clone.removeAttribute("style");
        clone.removeAttribute("class");
        if (["path", "rect", "text"].includes(element.tagName)) {
          for (const property of ["fill", "stroke", "stroke-width", "stroke-linecap", "stroke-linejoin", "stroke-dasharray", "fill-rule", "opacity"]) clone.setAttribute(property, style.getPropertyValue(property));
        }
        if (element.tagName === "text") {
          const key = characters.length;
          clone.setAttribute("data-outline", key);
          characters.push({
            text: element.textContent, family: style.fontFamily, weight: style.fontWeight,
            size: parseFloat(style.fontSize), positions: [...element.textContent].map((_, i) => {
              const point = element.getStartPositionOfChar(i);
              return [point.x, point.y];
            }),
          });
        }
      });
      svg.setAttribute("xmlns", "http://www.w3.org/2000/svg");
      const { width, height } = original.viewBox.baseVal;
      svg.setAttribute("width", width); svg.setAttribute("height", height);
      const background = document.createElementNS(svg.namespaceURI, "rect");
      background.setAttribute("width", width); background.setAttribute("height", height);
      background.setAttribute("fill", getComputedStyle(document.documentElement).getPropertyValue("--surface").trim());
      svg.insertBefore(background, svg.firstChild);
      return { svg: new XMLSerializer().serializeToString(svg), characters };
    });
    const conversion = spawnSync("python3", [path.join(directory, "export-svg.py")], { input: JSON.stringify(payload), encoding: "utf8", maxBuffer: 20 * 1024 * 1024 });
    assert.equal(conversion.status, 0, conversion.stderr);
    await writeFile(path.join(directory, "platform-architecture.svg"), conversion.stdout);
    await writeFile(path.join(root, "docs/platform-architecture.svg"), conversion.stdout);
    const svgPage = await context.newPage();
    const exportResponse = await svgPage.goto(`${origin}/diagram/platform-architecture.svg`);
    assert(exportResponse.ok());
    assert.equal(await svgPage.locator("parsererror").count(), 0, "Exported SVG must parse");
    assert.equal(await svgPage.locator("text").count(), 0, "Export has no unresolved font dependencies");
    await svgPage.setViewportSize({ width: architecture.spec.w, height: architecture.spec.h });
    await svgPage.screenshot({ path: path.join(screenshots, "architecture-svg.png"), timeout: 60000 });
    await svgPage.close();
  }
  await page.getByRole("button", { name: "Switch to dark theme" }).click();
  assert.equal(await page.locator("html").getAttribute("data-theme"), "dark");
  assert.deepEqual(await inspect(), [], "Dark diagram geometry must be readable");
  await page.screenshot({ path: path.join(screenshots, "architecture-dark.png"), fullPage: true });
  await page.setViewportSize({ width: 390, height: 844 });
  assert.deepEqual(await inspect(), [], "Narrow layout must retain readable, scrollable boards");
  assert(await page.locator(".board").first().evaluate((element) => element.scrollWidth > element.clientWidth));
  await page.locator(".board").first().evaluate((element) => { element.scrollLeft = element.scrollWidth; });
  await page.screenshot({ path: path.join(screenshots, "architecture-narrow.png"), fullPage: true });
  await page.getByRole("button", { name: "Switch to light theme" }).click();
  assert.deepEqual(await inspect(), [], "Narrow light geometry must be readable");
  assert.deepEqual(external, [], "Diagram must make no external requests");
  assert.deepEqual(errors, [], "No browser, resource, or CSP errors");
  console.log("PASS: desktop 1440, narrow 390, light/dark, reduced motion, font loading, node and text geometry, routed connectors, strict CSP, no external requests.");
  await context.close();
} finally {
  if (browser) await browser.close();
  await new Promise((resolve) => server.close(resolve));
}
