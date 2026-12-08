#!/usr/bin/env node
// Hermetic UI behavior against explicitly synthetic API fixtures.
// Live OIDC/scoped-resource acceptance remains in platform-browser.mjs.
import assert from "node:assert/strict";
import { createServer } from "node:http";
import { readFile } from "node:fs/promises";
import { createRequire } from "node:module";
import path from "node:path";
import { fileURLToPath } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const require = createRequire(import.meta.url);
let playwright;
for (const location of [
  process.env.PLAYWRIGHT_MODULE_PATH,
  "./platform/node_modules/playwright",
].filter(Boolean)) {
  try { playwright = require(location); break; } catch (_) { /* Try the next existing dependency. */ }
}
assert(playwright?.chromium, "Playwright is required. Run npm ci --prefix test/e2e/platform.");
const stacks = Array.from({ length: 53 }, (_, i) => ({
  id: `s${i}`, name: `fixture-cache-${i}`, namespace: "fixture",
  team: i % 2 ? "payments" : "platform", environment: i % 2 ? "prod" : "dev",
  status: "Succeeded", module: "redis", release: "fixture-v1", latestRun: i === 0 ? "r0" : "",
}));
const runs = Array.from({ length: 31 }, (_, i) => ({
  id: `r${i}`, stackId: "s0", kind: "plan", status: "Succeeded",
  planDigest: "f".repeat(64), changes: [],
  requestedBy: "fixture-user", createdAt: new Date(Date.UTC(2026, 11, 3, 0, 0, 31 - i)).toISOString(),
}));
const nestedModule = 'module.fleet["east.us"].module.cache[0].module.cache["repeated"].module.services[1].module.cache["quoted\\".key"]';
runs.push({ id: "r31", stackId: "s0", kind: "drift", status: "Succeeded", planDigest: "f".repeat(64), changes: [], createdAt: "2026-12-04T00:00:00Z" });
runs[0].changes = [
  { address: "redis.cache", actions: ["update"], before: { size: "small", stable: "must-not-repeat" }, after: { size: "medium", stable: "must-not-repeat" } },
  ...Array.from({ length: 52 }, (_, i) => ({
    address: `${nestedModule}.redis.cache["node.${i}"]`, actions: ["update"],
    before: {}, after: Object.fromEntries(Array.from({ length: 205 }, (_, j) => [`field${j}`, j])),
  })),
];
const requests = [], mutations = [];
const paged = (items, query) => {
  const limit = Number(query.get("limit")), offset = Number(query.get("offset"));
  assert(query.has("limit") && query.has("offset"), "UI must request bounded pages");
  assert(limit >= 1 && limit <= 100 && offset >= 0);
  return { items: items.slice(offset, offset + limit), total: items.length, limit, offset, hasMore: offset + limit < items.length };
};
const server = createServer(async (req, res) => {
  try {
    const url = new URL(req.url, "http://fixture.test");
    const p = url.pathname;
    if (!["GET", "HEAD"].includes(req.method)) { mutations.push(p); res.writeHead(405).end(); return; }
    if (p.startsWith("/api/")) {
      requests.push(p + url.search);
      const admin = req.headers.cookie?.includes("fixture_role=admin");
      const moduleEditor = admin || /fixture_role=(owner|editor)/.test(req.headers.cookie || "");
      let data, status = 200;
      if (p === "/api/v1/me") data = { subject: "fixture-user", csrfToken: "fixture-only", capabilities: { audit: !!admin, adminSettings: !!admin } };
      else if (p === "/api/v1/stacks") {
        const q = url.searchParams;
        const filtered = stacks.filter((s) => (!q.get("team") || s.team === q.get("team")) &&
          (!q.get("environment") || s.environment === q.get("environment")) &&
          (!q.get("search") || s.name.includes(q.get("search"))));
        data = { ...paged(filtered, q), facets: { teams: ["payments", "platform"], environments: ["dev", "prod"] } };
      } else if (p === "/api/v1/stacks/s0/runs") {
        const filtered = runs.filter((run) => !url.searchParams.get("kind") || run.kind === url.searchParams.get("kind"));
        const dated = filtered.filter((run) => !url.searchParams.get("before") || new Date(run.createdAt) <= new Date(url.searchParams.get("before")));
        data = { ...paged(dated, url.searchParams), latestRun: filtered[0]?.id || "" };
      }
      else if (/^\/api\/v1\/stacks\/s\d+\/runs$/.test(p)) data = paged([], url.searchParams);
      else if (p === "/api/v1/stacks/s0/source") data = {
        ownership: "Fixture GitOps", summary: "Edit fixture Helm values, then reconcile the fixture Catalog.",
        locations: [{ label: "Fixture Helm values", location: "fixtures/catalog.values.yaml", url: "javascript:alert(1)" }],
        manifest: { language: "yaml", content: "kind: Catalog\nmetadata:\n  name: fixture-cache-0" },
        module: { name: "redis", release: "fixture-v1" }, actions: [],
      };
      else if (/^\/api\/v1\/stacks\/s\d+$/.test(p)) data = stacks.find((s) => p.endsWith("/" + s.id));
      else if (/^\/api\/v1\/runs\/r\d+\/logs$/.test(p)) data = { lines: ["Fixture execution output, not a live run."] };
      else if (/^\/api\/v1\/runs\/r\d+\/plan$/.test(p)) data = {
        runId: p.split("/")[4], planDigest: "f".repeat(64),
        resourceCount: (runs.find((r) => r.id === p.split("/")[4])?.changes.length || 0) + 1, unchangedResources: ["redis.connection"],
        publishedPlan: { format_version: "1.2", resource_changes: [
          ...(runs.find((r) => r.id === p.split("/")[4])?.changes || []).map(({ address, actions, before, after }) => ({ address, change: { actions, before, after } })),
          { address: "redis.connection", change: { actions: ["no-op"] } },
        ] },
      };
      else if (/^\/api\/v1\/runs\/r\d+$/.test(p)) data = runs.find((r) => p.endsWith("/" + r.id));
      else if (p === "/api/v1/audit") {
        if (!admin) { status = 403; data = { error: "Admin capability required" }; }
        else data = paged([{ sequence: 1, time: "2026-12-03T00:00:00Z", actor: "fixture-admin", action: "run.approved", stackId: "s0", runId: "r0", detail: JSON.stringify({ reason: "Fixture exact-plan review" }) }], url.searchParams);
      } else if (p === "/api/v1/modules") data = [{ name: "redis", description: "Fixture module", release: "fixture-v1" }];
      else if (p === "/api/v1/modules/redis") data = {
        name: "redis", release: "fixture-v1", description: "Fixture module", engines: ["tofu"], documentation: "Fixture source preview, not production module content.",
        capabilities: { configurePolicy: !!moduleEditor },
        source: { kind: "published", location: "fixtures/modules/redis", revision: "fixture-v1" },
        inputs: { size: "1" }, files: [{ name: "main.tf", language: "hcl", content: 'variable "size" { default = 1 }', digest: "fixture-digest" }],
      };
      else if (p === "/api/v1/workspace") data = {
        title: "Synthetic fixture workspace", mode: "Test", description: "Read-only browser fixture.",
        locations: [{ label: "Fixture values", location: "fixtures/catalog.values.yaml" }],
        workflow: [{ title: "Edit source", description: "Update the fixture source." }],
        clients: { binary: "infractl", commands: [{ label: "Open TUI", command: "infractl tui", description: "Command rendering fixture, not a terminal recording." }] },
        limitations: ["Synthetic browser fixtures do not prove live deployment behavior."],
      };
      else { status = 404; data = { error: "Fixture not found" }; }
      res.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(data));
      return;
    }
    if (p === "/docs") {
      res.writeHead(200, {
        "Content-Type": "text/html",
        "Content-Security-Policy": "default-src 'none'; base-uri 'none'; frame-ancestors 'none'",
      }).end('<!doctype html><html lang="en"><title>Documentation fixture</title><h1>Documentation fixture</h1><a id="docs-architecture" href="/diagram/index.html">Architecture</a></html>');
      return;
    }
    const asset = p === "/app.js" || p === "/styles.css" || p.startsWith("/diagram/");
    assert(!p.includes(".."), "Unsafe fixture path");
    const file = path.join(root, "pkg/platform/web", asset ? p : p === "/docs" ? "docs.html" : "index.html");
    const content = await readFile(file);
    const ext = path.extname(file);
    const types = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".woff2": "font/woff2", ".svg": "image/svg+xml" };
    const diagram = p.startsWith("/diagram/") && ext === ".html";
    res.writeHead(200, {
      "Content-Type": types[ext] || "application/octet-stream",
      "Content-Security-Policy": `default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'${diagram ? " data:" : ""}; font-src 'self'; frame-src 'self'; frame-ancestors '${diagram ? "self" : "none"}'; base-uri 'none'; object-src 'none'`,
      "X-Frame-Options": diagram ? "SAMEORIGIN" : "DENY",
    }).end(content);
  } catch (_) { res.writeHead(404).end("Not found"); }
});
await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
const base = `http://127.0.0.1:${server.address().port}`;
let browser;
try {
  browser = await playwright.chromium.launch({ headless: true });
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 } });
  const page = await context.newPage();
  const errors = [], cspErrors = [];
  page.on("pageerror", (e) => errors.push(e.name));
  page.on("console", (e) => { if (e.type() === "error" && /content security policy|refused to/i.test(e.text())) cspErrors.push("CSP violation"); });
  const fleetLoaded = async () => {
    await page.waitForFunction(() => document.getElementById("fleet-updated")?.textContent.startsWith("Fetched") && !document.getElementById("refresh").disabled);
  };
  await page.goto(base);
  await fleetLoaded();
  assert.equal(await page.locator("#fleet-body tr").count(), 25);
  await page.locator("#fleet-pagination a", { hasText: "Next" }).click();
  await page.waitForURL(/offset=25/);
  await fleetLoaded();
  assert.equal(await page.locator("#fleet-body tr").count(), 25);
  assert.equal(await page.locator("#fleet-body .stack-link").first().textContent(), "fixture-cache-25");
  await page.locator("#search").fill("cache-0");
  await page.waitForURL(/search=cache-0/);
  await fleetLoaded();
  assert.equal(new URL(page.url()).searchParams.has("offset"), false);
  assert.equal(await page.locator("#fleet-body tr").count(), 1);
  const fleetURL = page.url();
  const href = await page.locator("#fleet-body .stack-link").getAttribute("href");
  assert(href.startsWith("/stacks/s0?"));
  await page.locator("#fleet-body .stack-link").click();
  await page.waitForFunction(() => document.getElementById("stack-name")?.textContent === "fixture-cache-0" && !document.getElementById("refresh-detail").disabled);
  assert.equal(await page.locator("#fleet-view").isVisible(), false);
  assert.equal(requests.some((p) => p.startsWith("/api/v1/audit")), false);
  assert.equal(await page.locator("#pane-changes").isVisible(), true, "open a plan, not an empty context panel");
  assert.equal(await page.locator("#run-workspace").isVisible(), true);
  assert.equal(await page.locator("#run-workspace").evaluate((el) =>
    el.previousElementSibling.classList.contains("tabs") && !el.querySelector(".tabs")), true, "run controls belong below navigation, not in the stack header");
  assert.match(await page.locator("#plan-output").textContent(), /SAVED INFRASTRUCTURE PLAN/);
  assert.match(await page.locator("#plan-output").textContent(), /53 to change/);
  assert.equal(await page.locator("#run-history, #run-select").count(), 0, "no dedicated History section or run dropdown");
  assert.equal(await page.locator("#run-picker-panel").isVisible(), false, "dated plan selector is closed by default");
  assert.match(await page.locator("#run-picker-toggle").textContent(), /Plan/);
  assert.equal(await page.locator("#change-list button").count(), 25, "resource rendering is bounded");
  assert.equal(await page.locator(".attribute-diff tbody tr").count(), 1);
  assert.match(await page.locator("#changes").textContent(), /small/);
  assert(!(await page.locator("#changes").textContent()).includes("must-not-repeat"), "unchanged attributes do not clutter the diff");
  const resourceSwitch = page.getByRole("switch", { name: "Raw resource", exact: true });
  await resourceSwitch.focus();
  await resourceSwitch.press("Space");
  assert.match(await page.getByRole("region", { name: "Selected resource changes" }).getByLabel("Resource plan text").textContent(), /"small" -> "medium"/);
  assert.equal(await resourceSwitch.isChecked(), true);
  assert.equal(await resourceSwitch.evaluate((el) => el === document.activeElement), true, "resource switch retains focus after keyboard activation");
  await page.locator("#changes summary", { hasText: "JSON" }).click();
  const rawResource = JSON.parse(await page.getByLabel("Published resource JSON").textContent());
  assert.equal(rawResource.address, "redis.cache");
  assert.equal(rawResource.change.after.stable, "must-not-repeat", "raw JSON includes unchanged published attributes");
  await resourceSwitch.uncheck();
  await page.locator("#change-search").fill("redis.cache");
  const planSwitch = page.getByRole("switch", { name: "Raw plan", exact: true });
  await planSwitch.focus();
  await planSwitch.press("Space");
  assert.equal(await planSwitch.isChecked(), true, "Space enables the whole-plan switch");
  assert.equal(await page.locator("#change-review").isVisible(), false);
  const fullText = await page.getByLabel("Full plan text").textContent();
  assert(fullText.includes('node.51'), "full plan is not limited by the search or the resource page");
  await page.locator("#raw-plan summary", { hasText: "JSON" }).click();
  const fullJSON = JSON.parse(await page.getByLabel("Published plan JSON").textContent());
  assert.equal(fullJSON.resource_changes.length, 54);
  await page.setViewportSize({ width: 390, height: 844 });
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true, "raw plan fits mobile without page-wide scrolling");
  await page.setViewportSize({ width: 1440, height: 1000 });
  await planSwitch.uncheck();
  assert.equal(await planSwitch.isChecked(), false);
  await page.locator("#change-search").fill("");
  await page.locator("#change-list button").nth(1).click();
  assert.equal(await page.locator("#change-list button").nth(1).evaluate((el) => el === document.activeElement), true, "resource selection retains keyboard focus");
  assert.equal(await page.locator("#changes > .selected-module").textContent(), nestedModule, "deep repeated module instances remain distinct");
  assert.equal(await page.locator(".attribute-diff tbody tr").count(), 100, "attribute rendering is bounded");
  await page.getByRole("button", { name: "Next attributes", exact: true }).click();
  assert.match(await page.locator(".attribute-diff tbody tr").first().textContent(), /field100/);
  await page.getByRole("button", { name: "Next attributes", exact: true }).click();
  assert.equal(await page.locator(".attribute-diff tbody tr").count(), 5);
  await page.getByRole("button", { name: "Next resources", exact: true }).click();
  assert.match(await page.locator("#change-pagination").textContent(), /26-50 of 53/);
  await page.getByRole("button", { name: "Next resources", exact: true }).click();
  assert.equal(await page.locator("#change-list button").count(), 3);
  await page.locator("#change-search").fill("node.4");
  assert.equal(await page.locator("#change-list button").count(), 11);
  assert.equal(await page.locator("#change-search").evaluate((el) => el === document.activeElement), true, "filtering does not steal focus");
  await page.locator("#change-search").fill("unmatched-resource");
  assert.match(await page.locator("#changes").textContent(), /No matching resources/);
  await page.locator("#change-search").fill("redis.connection");
  assert.equal(await page.locator("#change-list button").count(), 0, "unchanged inventory is opt-in for changed plans");
  await page.locator("#include-unchanged").check();
  assert.equal(await page.locator("#change-list button").count(), 1);
  assert.match(await page.locator("#changes").textContent(), /No changes proposed at plan time/);
  await page.locator("#change-search").fill("");
  await page.locator("#include-unchanged").uncheck();
  const contrast = await page.evaluate(() => {
    const luminance = (color) => {
      const rgb = color.match(/[\d.]+/g).slice(0, 3).map((part) => {
        const c = Number(part) / 255;
        return c <= .04045 ? c / 12.92 : ((c + .055) / 1.055) ** 2.4;
      });
      return rgb[0] * .2126 + rgb[1] * .7152 + rgb[2] * .0722;
    };
    const ratio = (a, b) => (Math.max(a, b) + .05) / (Math.min(a, b) + .05);
    return ["#create-plan", "#create-drift", "#tab-changes", "#tab-source", "#run-picker-toggle"].map((selector) => {
      const style = getComputedStyle(document.querySelector(selector));
      const bg = luminance(style.backgroundColor);
      return { selector, text: ratio(luminance(style.color), bg), boundary: ratio(luminance(style.borderTopColor), bg) };
    });
  });
  for (const control of contrast) {
    assert(control.text >= 4.5, `${control.selector} text must meet normal-text contrast: ${JSON.stringify(control)}`);
    // Filled primary/selected controls use their contrasting surface as the boundary.
    if (!["#create-plan", "#tab-changes"].includes(control.selector)) {
      assert(control.boundary >= 3, `${control.selector} boundary must remain distinguishable`);
    }
  }
  assert.equal(await page.locator("#technical-details, #switch-user").count(), 0, "no global technical footer or redundant account control");
  assert.equal(await page.locator("#run-context").isVisible(), false, "run diagnostics belong to Logs, not the default plan view");
  await page.locator("#tab-execution").click();
  await page.locator("#run-context").waitFor({ state: "visible" });
  assert.match(await page.locator("#run-context").textContent(), /Run IDr0/);
  for (const [tab, run] of [["logs", "r1"], ["changes", "r2"]]) {
    const pane = tab === "logs" ? "execution" : "changes";
    await page.locator(`#tab-${pane}`).click();
    await page.locator("#run-picker-toggle").click();
    const choice = page.locator(`#run-list a[href*="run=${run}"]`).first();
    assert.equal(new URL(await choice.getAttribute("href"), base).searchParams.get("tab"), tab, "history links follow the currently selected tab");
    await choice.click();
    await page.waitForFunction(() => !document.getElementById("run-picker-toggle").disabled);
    assert.equal(new URL(page.url()).searchParams.get("tab"), tab, "selecting history preserves the current tab");
    assert.equal(await page.locator(`#pane-${pane}`).isVisible(), true);
    assert.equal(await page.locator(`#pane-${tab === "logs" ? "changes" : "execution"}`).isVisible(), false);
  }
  await page.locator("#tab-execution").click();
  await page.locator("#latest-run").click();
  await page.waitForFunction(() => !document.getElementById("run-picker-toggle").disabled);
  assert.equal(new URL(page.url()).searchParams.get("tab"), "logs", "View latest uses the active tab, not the tab when history loaded");
  assert.equal(await page.locator("#pane-execution").isVisible(), true);
  let releaseDrift;
  const driftGate = new Promise((resolve) => { releaseDrift = resolve; });
  const delayDrift = async (route) => {
    if (new URL(route.request().url()).searchParams.get("kind") === "drift") await driftGate;
    await route.continue();
  };
  await page.route("**/api/v1/stacks/s0/runs?*", delayDrift);
  const driftRequest = page.waitForRequest((request) => new URL(request.url()).searchParams.get("kind") === "drift");
  await page.locator("#kind-drift").click();
  await page.waitForURL(/kind=drift/);
  await driftRequest;
  try {
    assert.equal(await page.locator("#pane-execution").isVisible(), true, "Logs remains visible while the next run loads");
    assert.equal(await page.locator("#pane-changes").isVisible(), false, "no temporary jump to Plan during loading");
  } finally { releaseDrift(); }
  await page.waitForFunction(() => !document.getElementById("refresh-detail").disabled);
  await page.unroute("**/api/v1/stacks/s0/runs?*", delayDrift);
  assert.equal(new URL(page.url()).searchParams.get("tab"), "logs");
  assert.equal(await page.locator("#pane-execution").isVisible(), true);
  assert.equal(await page.locator("#pane-changes").isVisible(), false);
  assert.equal(await page.locator("#tab-changes").textContent(), "Drift");
  assert.equal(await page.locator("#run-picker-toggle").getAttribute("data-run-id"), "r31");
  await page.locator("#kind-plan").click();
  await page.waitForURL(/kind=plan/);
  await page.waitForFunction(() => !document.getElementById("refresh-detail").disabled);
  assert.equal(await page.locator("#pane-execution").isVisible(), true);
  assert.equal(await page.locator("#run-picker-toggle").getAttribute("data-run-id"), "r0");
  assert.equal(await page.locator("#digests, #analyze, #purpose, #analysis-result").count(), 0, "opaque hashes and unscoped AI controls are absent");
  assert(!(await page.locator("#detail").innerText()).includes("f".repeat(64)), "plan hash does not leak into visible run context");
  const rows = await page.locator("#run-context .context-item").evaluateAll((items) => items.map((item) => ({
    y: item.getBoundingClientRect().y, x: item.querySelector("dd").getBoundingClientRect().x,
  })));
  assert(rows.length > 1 && rows.every((row, i) => row.x === rows[0].x && (!i || row.y > rows[i - 1].y)), "metadata is vertical with left-aligned values");
  await page.locator("#tab-context").click();
  await page.locator("#stack-details").waitFor({ state: "visible" });
  assert.equal(await page.locator("#run-context").isVisible(), false);
  assert.equal(await page.locator("#run-workspace").isVisible(), false);
  await page.keyboard.press("Tab");
  await page.locator("#tab-source").focus();
  assert.equal(await page.locator("#tab-source").evaluate((el) => getComputedStyle(el).outlineStyle), "solid", "tabs have a visible keyboard focus ring");
  await page.keyboard.press("ArrowRight");
  await page.waitForURL(/tab=changes/);
  await page.locator("#pane-changes").waitFor({ state: "visible" });
  assert.equal(await page.locator("#decision-panel").isVisible(), false, "completed runs do not show unusable decision forms");
  await page.locator("#run-picker-toggle").click();
  assert.equal(await page.locator("#run-picker-toggle").getAttribute("aria-expanded"), "true");
  assert.equal(await page.locator("#run-before").evaluate((el) => el === document.activeElement), true);
  await page.keyboard.press("Escape");
  assert.equal(await page.locator("#run-picker-panel").isVisible(), false);
  assert.equal(await page.locator("#run-picker-toggle").evaluate((el) => el === document.activeElement), true);
  await page.locator("#run-picker-toggle").click();
  assert.equal(await page.locator("#run-list a").count(), 25);
  assert.equal(await page.locator("#run-list time").first().getAttribute("datetime"), runs[0].createdAt);
  assert.match(await page.locator("#run-list a").first().textContent(), /2026.*Latest/);
  await page.locator("#run-before").fill(await page.evaluate(() => {
    const date = new Date("2026-12-03T00:00:10Z");
    return new Date(date.getTime() - date.getTimezoneOffset() * 60000).toISOString().slice(0, 19);
  }));
  await page.locator("#run-filter button[type=submit]").click();
  await page.waitForURL(/runBefore=/);
  await page.waitForFunction(() => !document.getElementById("refresh-detail").disabled);
  assert.equal(await page.locator("#run-list a").count(), 10);
  assert.equal(await page.locator("#run-list time").first().getAttribute("datetime"), "2026-12-03T00:00:10.000Z");
  assert.equal(await page.locator("#run-picker-toggle").getAttribute("data-run-id"), "r0", "date lookup must not silently switch the displayed plan");
  await page.locator("#run-list a").first().click();
  await page.waitForURL(/run=r21/);
  await page.waitForFunction(() => !document.getElementById("run-picker-toggle").disabled);
  assert.equal(await page.locator("#run-selection").textContent(), "Historical", "filtered latest result is still historical");
  for (const selector of ["#kind-plan", "#kind-drift", "#refresh-detail", "#create-drift", "#create-plan"]) {
    assert.equal(await page.locator(selector).isVisible(), false, `${selector} is absent from historical views`);
  }
  assert.equal(await page.locator("#run-picker-panel").isVisible(), false);
  assert.equal(await page.locator("#run-picker-toggle").evaluate((el) => el === document.activeElement), true);
  await page.locator("#tab-execution").click();
  assert.equal(await page.locator("#run-actions").isVisible(), false, "historical Logs are also read-only");
  await page.locator("#latest-run").click();
  await page.waitForFunction(() => !document.getElementById("refresh-detail").disabled);
  assert.equal(new URL(page.url()).searchParams.has("runBefore"), false);
  assert.equal(await page.locator("#run-selection").textContent(), "Latest");
  for (const selector of ["#kind-plan", "#kind-drift", "#refresh-detail", "#create-drift", "#create-plan"]) {
    assert.equal(await page.locator(selector).isVisible(), true, `View latest restores ${selector}`);
  }
  await page.locator("#tab-changes").click();
  await page.locator("#run-picker-toggle").click();
  await page.locator("#stack-name").click();
  assert.equal(await page.locator("#run-picker-panel").isVisible(), false, "clicking outside dismisses the selector");
  await page.locator("#run-picker-toggle").click();
  await page.locator("#tab-source").click();
  assert.equal(await page.locator("#run-picker-panel").isVisible(), false, "leaving run views closes the picker");
  assert.equal(await page.locator("#run-workspace").isVisible(), false);
  await page.locator("#tab-changes").click();
  await page.locator("#run-picker-toggle").click();
  await page.locator("#run-before").fill("2025-01-01T00:00:00");
  await page.locator("#run-filter button[type=submit]").click();
  await page.waitForURL(/runBefore=2025/);
  await page.waitForFunction(() => !document.getElementById("refresh-detail").disabled);
  assert.equal(await page.locator("#run-list a").count(), 0);
  assert.match(await page.locator("#run-picker-state").textContent(), /No runs on or before that time/);
  assert.equal(await page.locator("#run-picker-toggle").getAttribute("data-run-id"), "r0", "an empty lookup must not discard the displayed plan");
  await page.locator("#clear-run-before").click();
  await page.waitForURL((url) => !url.searchParams.has("runBefore"));
  await page.waitForFunction(() => !document.getElementById("refresh-detail").disabled);
  assert.equal(await page.locator("#run-list a").count(), 25);
  await page.locator("#run-pagination a", { hasText: "Next" }).click();
  await page.waitForURL(/runOffset=25/);
  await page.locator('#run-list a[href*="run=r26"]').click();
  await page.waitForURL(/run=r26/);
  await page.waitForFunction(() => !document.getElementById("run-picker-toggle").disabled);
  assert.equal(await page.locator("#run-selection").textContent(), "Historical");
  await page.reload();
  await page.waitForFunction(() => !document.getElementById("run-picker-toggle").disabled);
  assert.equal(await page.locator("#run-actions").isVisible(), false, "historical deep links stay read-only after reload");
  assert.equal(await page.locator("#run-picker-toggle").getAttribute("data-run-id"), "r26");
  assert.equal(await page.locator("#run-picker-panel").isVisible(), false, "refreshing an older deep link does not auto-open history");
  for (const id of ["tab-context", "tab-source", "tab-insights", "source-location"]) {
    assert.equal(await page.locator("#" + id).isVisible(), false, "history contains only run evidence");
  }
  const sourceRequests = requests.filter((url) => url.endsWith("/source")).length;
  const historicalSource = new URL(page.url());
  historicalSource.searchParams.set("tab", "source");
  await page.goto(historicalSource.href);
  await page.waitForFunction(() => !document.getElementById("run-picker-toggle").disabled);
  assert.equal(await page.locator("#pane-changes").isVisible(), true, "historical source deep links select the plan");
  assert.equal(new URL(page.url()).searchParams.get("tab"), "changes");
  assert.equal(requests.filter((url) => url.endsWith("/source")).length, sourceRequests, "history never requests a live manifest");
  await page.locator("#latest-run").click();
  await page.waitForFunction(() => !document.getElementById("refresh-detail").disabled);
  await page.locator("#tab-source").click();
  await page.locator("#pane-source").waitFor({ state: "visible" });
  await page.getByText("Desired configuration", { exact: true }).waitFor();
  assert.equal(await page.locator("#run-workspace").isVisible(), false, "manifest review is not cluttered with run controls");
  assert.equal(await page.locator("#stack-source > :first-child h3").textContent(), "Desired configuration", "actual YAML leads the Manifest tab");
  await page.locator("#tab-context").click();
  assert.equal(await page.locator("#pane-context").isVisible(), true);
  await page.locator("#tab-insights").click();
  assert.equal(await page.locator("#run-workspace").isVisible(), false, "Insights has no historical selection controls");
  await page.locator("#tab-source").click();
  assert.match(await page.locator("#stack-source").textContent(), /fixtures\/catalog.values.yaml/);
  assert.equal(await page.locator('#stack-source a[href^="javascript:"]').count(), 0);
  await page.locator("#return-fleet").click();
  await fleetLoaded();
  assert.equal(page.url(), fleetURL);
  await page.goBack();
  await page.locator("#pane-source").waitFor({ state: "visible" });
  assert.equal(await page.locator("#fleet-view").isVisible(), false);
  await page.goForward();
  await fleetLoaded();
  assert.equal(page.url(), fleetURL);
  assert.equal(await page.locator("#nav-audit").isVisible(), false);
  assert.equal(await page.locator("#nav-admin").isVisible(), false);
  await page.goto(base + "/admin");
  await page.getByText("Administration access is required.", { exact: false }).waitFor();
  assert.equal(await page.locator("#admin-form").isVisible(), false);
  assert.equal(await page.locator("#reload-admin").isVisible(), false);
  assert.equal(requests.some((p) => p.startsWith("/api/v1/admin/settings")), false, "ordinary users must not request admin settings even on direct navigation");
  await page.goto(base + "/modules/redis");
  await page.getByRole("heading", { name: "Source", exact: true }).waitFor();
  assert.equal(await page.locator("#module-admin-link").isVisible(), false);
  assert.equal(await page.locator("#module-administration").isVisible(), false);
  assert.equal(requests.some((p) => p.endsWith("/redis/settings")), false, "catalog readers do not request module administration");
  await page.goto(base + "/audit");
  await page.getByText("Admin audit access is required.", { exact: false }).waitFor();
  assert.equal(requests.some((p) => p.startsWith("/api/v1/audit")), false);
  await context.addCookies([{ name: "fixture_role", value: "admin", url: base }]);
  await page.reload();
  await page.locator(".audit-entry").waitFor();
  await page.getByText("Inspect event JSON", { exact: true }).click();
  assert.match(await page.locator(".audit-entry pre").textContent(), /"reason": "Fixture exact-plan review"/);
  let settings = {
    revision: 7, updatedAt: "2026-12-03T00:00:00Z", updatedBy: "fixture-admin",
    bindings: [{ group: "platform-admins", role: "admin", teams: ["*"], namespaces: ["*"] }],
    approvalRules: [],
    planPolicy: { allowedEngines: ["tofu"], allowedModules: ["redis"], allowDeletes: false, allowReplacements: false, maxChanges: 10, requiredTags: {} },
    modules: [{ name: "redis", release: "fixture-v1", engines: ["tofu"] }],
    environments: ["dev", "prod"], tenants: [{ team: "payments", namespace: "apps" }],
    bootstrapAdminGroups: ["platform-admins"], externalPolicyEnabled: true,
  };
  const settingsSaves = [];
  let settingsLoads = 0, conflictSettings = false;
  await page.route("**/api/v1/admin/settings", async (route) => {
    if (route.request().method() === "GET") {
      settingsLoads++;
      await route.fulfill({ json: settings });
      return;
    }
    assert.equal(route.request().method(), "PUT");
    assert.equal(route.request().headers()["x-csrf-token"], "fixture-only");
    const body = route.request().postDataJSON();
    assert.deepEqual(Object.keys(body).sort(), ["approvalRules", "bindings", "planPolicy", "revision"]);
    settingsSaves.push(body);
    if (conflictSettings) { await route.fulfill({ status: 409, json: { error: "Revision changed" } }); return; }
    assert.equal(body.revision, settings.revision);
    settings = { ...settings, ...body, revision: settings.revision + 1 };
    await route.fulfill({ json: settings });
  });
  await page.locator("#nav-admin").click();
  await page.locator("#admin-form").waitFor({ state: "visible" });
  assert.match(await page.locator("#admin-status").textContent(), /External policy/);
  const bootstrap = page.locator("#admin-bindings .admin-row").first();
  assert.match(await bootstrap.textContent(), /Protected bootstrap/);
  assert.equal(await bootstrap.locator("input:enabled, select:enabled, button:enabled").count(), 0);
  assert.equal(await page.locator("#admin-form textarea").count(), 0, "admin settings are structured forms, not raw JSON");
  await page.locator("#add-binding").click();
  const binding = page.locator("#admin-bindings .admin-row").nth(1);
  await binding.getByLabel("Group", { exact: true }).fill("reviewers");
  await binding.getByLabel("Role", { exact: true }).selectOption("approver");
  for (const [label, value] of [["Teams", "payments"], ["Namespaces", "apps"], ["Environments", "dev"], ["Modules", "redis"]]) {
    await binding.getByLabel(label, { exact: true }).fill(value);
  }
  await page.locator("#add-approval-rule").click();
  const rule = page.locator("#admin-approval-rules .admin-row").first();
  for (const [label, value] of [["Rule name", "dev-redis"], ["Groups", "reviewers"], ["Teams", "payments"], ["Namespaces", "*"], ["Environments", "dev"], ["Modules", "redis"]]) {
    await rule.getByLabel(label, { exact: true }).fill(value);
  }
  await page.locator("#policy-max-changes").fill("25");
  await page.locator("#policy-deletes").check();
  await page.locator("#policy-replacements").check();
  await page.locator("#add-required-tag").click();
  await page.locator("#admin-required-tags").getByLabel("Tag key").fill("owner");
  await page.locator("#admin-required-tags").getByLabel("Required value").fill("payments");
  await page.locator("#save-admin").click();
  await page.getByText("Settings saved.", { exact: false }).waitFor();
  assert.equal(settingsSaves.length, 1);
  assert.deepEqual(settingsSaves[0].bindings[1], { group: "reviewers", role: "approver", teams: ["payments"], namespaces: ["apps"], environments: ["dev"], modules: ["redis"] });
  assert.deepEqual(settingsSaves[0].approvalRules[0], { name: "dev-redis", groups: ["reviewers"], teams: ["payments"], namespaces: ["*"], environments: ["dev"], modules: ["redis"] });
  assert.deepEqual(settingsSaves[0].planPolicy, { allowedEngines: ["tofu"], allowedModules: ["redis"], allowDeletes: true, allowReplacements: true, maxChanges: 25, requiredTags: { owner: "payments" } });
  assert.match(await page.locator("#admin-revision").textContent(), /Revision 8/);
  await page.setViewportSize({ width: 390, height: 844 });
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true, "admin forms fit mobile");
  await page.setViewportSize({ width: 1440, height: 1000 });
  conflictSettings = true;
  await page.locator("#policy-max-changes").fill("99");
  await page.locator("#save-admin").click();
  await page.getByText("Reload settings explicitly", { exact: false }).waitFor();
  assert.equal(await page.locator("#save-admin").isDisabled(), true);
  assert.equal(await page.locator("#policy-max-changes").inputValue(), "99", "conflict preserves unsaved draft");
  assert.equal(settingsLoads, 1, "conflict never silently reloads a newer revision");
  assert.equal(settingsSaves.length, 2, "conflict never retries automatically");
  await page.locator("#reload-admin").click();
  await page.waitForFunction(() => !document.getElementById("reload-admin").disabled);
  assert.equal(settingsLoads, 2);
  assert.equal(await page.locator("#policy-max-changes").inputValue(), "25");
  assert.equal(await page.locator("#save-admin").isDisabled(), false);
  let moduleSettings = {
    module: "redis", revision: 2, globalRevision: 8, updatedBy: "fixture-admin", updatedAt: "2026-12-03T00:00:00Z",
    ownerGroups: ["module-owners"], editorGroups: ["module-editors"], planPolicy: null,
    globalPolicy: settings.planPolicy, engines: ["tofu"], externalPolicyEnabled: true,
    capabilities: { configurePolicy: true, managePermissions: true },
  };
  const moduleSaves = [];
  let moduleConflict = false;
  await page.route("**/api/v1/modules/redis/settings", async (route) => {
    if (route.request().method() === "GET") { await route.fulfill({ json: moduleSettings }); return; }
    assert.equal(route.request().method(), "PUT");
    assert.equal(route.request().headers()["x-csrf-token"], "fixture-only");
    const body = route.request().postDataJSON();
    moduleSaves.push(body);
    if (moduleConflict) { await route.fulfill({ status: 409, json: { error: "Revision changed" } }); return; }
    assert.equal(body.revision, moduleSettings.revision);
    assert.equal(body.globalRevision, moduleSettings.globalRevision);
    moduleSettings = { ...moduleSettings, ...body, revision: moduleSettings.revision + 1 };
    await route.fulfill({ json: moduleSettings });
  });
  await page.locator("#nav-modules").click();
  await page.locator("#module-list h2 a").click();
  await page.getByRole("heading", { name: "Source", exact: true }).waitFor();
  assert.match(await page.locator("#module-detail").textContent(), /variable "size"/);
  await page.locator("#module-admin-form").waitFor({ state: "visible" });
  await page.locator("#module-admin-link").click();
  assert.equal(await page.locator("#module-custom-policy").isChecked(), false);
  assert.equal(await page.locator("#module-policy-fields").isVisible(), false);
  await page.locator("#module-administration summary", { hasText: "Global safeguards" }).click();
  assert.match(await page.locator("#module-global-policy").textContent(), /Also enforced/);
  await page.getByRole("switch", { name: "Additional module safeguards" }).check();
  await page.locator("#module-policy-max-changes").fill("3");
  await page.locator("#module-owner-groups").fill("module-owners, platform-owners");
  await page.locator("#add-module-tag").click();
  await page.locator("#module-required-tags").getByLabel("Tag key").fill("team");
  await page.locator("#module-required-tags").getByLabel("Required value").fill("cache");
  await page.locator("#save-module-admin").click();
  await page.getByText("Module settings saved.", { exact: true }).waitFor();
  assert.equal(moduleSaves.length, 1);
  assert.deepEqual(moduleSaves[0].ownerGroups, ["module-owners", "platform-owners"]);
  assert.deepEqual(moduleSaves[0].planPolicy.allowedModules, ["redis"]);
  assert.deepEqual(moduleSaves[0].planPolicy.requiredTags, { team: "cache" });
  assert.equal(moduleSaves[0].planPolicy.maxChanges, 3);
  moduleConflict = true;
  await page.locator("#module-policy-max-changes").fill("7");
  await page.locator("#save-module-admin").click();
  await page.getByText("Policy or permissions changed.", { exact: false }).waitFor();
  assert.equal(await page.locator("#save-module-admin").isDisabled(), true);
  assert.equal(await page.locator("#module-policy-max-changes").inputValue(), "7");
  moduleConflict = false;
  await page.locator("#reload-module-admin").click();
  await page.waitForFunction(() => !document.getElementById("reload-module-admin").disabled);
  assert.equal(await page.locator("#module-policy-max-changes").inputValue(), "3");
  for (const role of ["owner", "editor"]) {
    moduleSettings.capabilities.managePermissions = role === "owner";
    await context.addCookies([{ name: "fixture_role", value: role, url: base }]);
    await page.reload();
    await page.locator("#module-admin-form").waitFor({ state: "visible" });
    assert.equal(await page.locator("#nav-admin").isVisible(), false, "delegated module roles cannot manage global administration");
    assert.equal(await page.locator("#module-owner-groups").isEnabled(), role === "owner");
    assert.equal(await page.locator("#module-editor-groups").isEnabled(), role === "owner");
    await page.locator("#module-custom-policy").focus();
    await page.keyboard.press("Space");
    assert.equal(await page.locator("#module-custom-policy").isChecked(), false);
    await page.locator("#save-module-admin").click();
    await page.getByText("Module settings saved.", { exact: true }).waitFor();
    assert.equal(moduleSaves.at(-1).planPolicy, null, "off inherits global safeguards and does not disable them");
    await page.getByRole("switch", { name: "Additional module safeguards" }).check();
    await page.setViewportSize({ width: 390, height: 844 });
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true, "module administration fits mobile");
    await page.setViewportSize({ width: 1440, height: 1000 });
    if (role === "owner") {
      await page.locator("#save-module-admin").click();
      await page.getByText("Module settings saved.", { exact: true }).waitFor();
    }
  }
  assert.equal(await page.locator("#nav-guide, #guide-view, .command-card").count(), 0);
  assert(!requests.some((url) => url === "/api/v1/workspace"), "operational screens never load embedded guides");
  assert.doesNotMatch(await page.locator("main").innerText(), /Current limitations|CLI \/ TUI|infractl tui/);
  const docsPromise = context.waitForEvent("page");
  await page.locator("#nav-docs").click();
  const docs = await docsPromise;
  await docs.getByRole("heading", { name: "Documentation fixture", exact: true }).waitFor();
  await docs.locator("#docs-architecture").click();
  await docs.locator("svg").first().waitFor({ state: "attached" });
  assert.equal(await page.locator("iframe").count(), 0, "architecture must not be embedded in operational screens");
  await docs.close();
  await page.setViewportSize({ width: 390, height: 844 });
  assert.equal(await page.locator("#nav-docs").isVisible(), true, "documentation remains accessible on mobile");
  await page.locator("#nav-fleet").click();
  await fleetLoaded();
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), true);
  await page.locator("#fleet-body .stack-link").first().click();
  await page.waitForFunction(() => !document.getElementById("refresh-detail").disabled);
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), true, "stack page fits mobile without horizontal page scrolling");
  assert.equal(await page.locator("#run-picker-panel").isVisible(), false);
  await page.locator("#run-picker-toggle").click();
  assert.equal(await page.locator("#run-picker-panel").evaluate((el) => {
    const rect = el.getBoundingClientRect();
    return rect.left >= 0 && rect.right <= innerWidth && rect.top >= 0 && rect.bottom <= innerHeight;
  }), true, "date selector fits a narrow viewport");
  await page.locator("#close-run-picker").click();
  assert.equal(await page.locator("#run-picker-panel").isVisible(), false);
  assert(await page.locator("#create-plan").isVisible());
  const confirmation = await context.newPage();
  const decisions = [], nativeDialogs = [];
  let decisionStatus = "AwaitingApproval";
  confirmation.on("pageerror", (e) => errors.push(e.name));
  confirmation.on("dialog", async (dialog) => { nativeDialogs.push(dialog.type()); await dialog.dismiss(); });
  await confirmation.route("**/api/v1/runs/r0", (route) => route.fulfill({
    json: { ...runs[0], status: decisionStatus, requestedBy: "another-fixture-user" },
  }));
  await confirmation.route("**/api/v1/runs/r0/approve", async (route) => {
    assert.equal(route.request().method(), "POST");
    decisions.push(route.request().postDataJSON());
    decisionStatus = "Approved";
    await route.fulfill({ json: { ...runs[0], status: decisionStatus } });
  });
  await confirmation.goto(`${base}/stacks/s0`);
  await confirmation.locator("#approve").waitFor({ state: "visible" });
  await confirmation.waitForFunction(() => !document.getElementById("approve").disabled);
  assert.equal(await confirmation.locator("#run-summary").evaluate((el) => el.classList.contains("info") && !el.classList.contains("warn")), true, "routine approval uses informational styling, not an error warning");
  await confirmation.locator("#approve").click();
  await confirmation.locator("#decision-confirmation").waitFor({ state: "visible" });
  assert.equal(await confirmation.locator("#approve").isVisible(), false, "confirmation replaces the original approval button");
  assert.equal(await confirmation.locator("#deny").isVisible(), false, "alternative decisions are hidden while confirming");
  assert.equal(decisions.length, 0, "opening a confirmation must not submit an approval");
  assert.equal(await confirmation.locator("#confirm-decision").evaluate((el) => el === document.activeElement), true);
  await confirmation.keyboard.press("Escape");
  await confirmation.locator("#decision-confirmation").waitFor({ state: "hidden" });
  assert.equal(await confirmation.locator("#approve").isVisible(), true, "Escape restores the original approval button");
  assert.equal(await confirmation.locator("#approve").evaluate((el) => el === document.activeElement), true, "cancellation restores focus");
  await confirmation.locator("#approve").click();
  await confirmation.locator("#cancel-decision").click();
  assert.equal(await confirmation.locator("#approve").isVisible(), true, "Cancel restores the original approval button");
  assert.equal(decisions.length, 0, "Cancel must not submit an approval");
  await confirmation.locator("#approve").click();
  await confirmation.locator("#reason").fill("Updated optional comment");
  await confirmation.locator("#decision-confirmation").waitFor({ state: "hidden" });
  await confirmation.locator("#reason").fill("");
  await confirmation.locator("#approve").click();
  await confirmation.locator("#run-picker-toggle").click();
  await confirmation.locator('#run-list a[href*="run=r1"]').first().click();
  await confirmation.locator("#decision-confirmation").waitFor({ state: "hidden" });
  assert.equal(decisions.length, 0, "changing plans cancels the pending decision");
  await confirmation.locator("#run-picker-toggle").click();
  await confirmation.locator('#run-list a[href*="run=r0"]').click();
  await confirmation.waitForFunction(() => !document.getElementById("approve").disabled);
  await confirmation.setViewportSize({ width: 390, height: 844 });
  await confirmation.locator("#approve").click();
  assert.equal(await confirmation.locator("#approve").isVisible(), false, "mobile confirmation has no duplicate approval button");
  assert.equal(await confirmation.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), true, "inline confirmation fits mobile");
  await confirmation.locator("#confirm-decision").click();
  await confirmation.waitForFunction(() => document.getElementById("decision-panel").classList.contains("hidden"));
  assert.deepEqual(decisions, [{ planDigest: "f".repeat(64), reason: "" }], "explicit confirmation submits only the selected digest and optional comment");
  assert.deepEqual(nativeDialogs, [], "no browser-native dialogs are allowed");
  await confirmation.close();
  const selfReview = await context.newPage();
  selfReview.on("pageerror", (e) => errors.push(e.name));
  selfReview.on("dialog", async (dialog) => { nativeDialogs.push(dialog.type()); await dialog.dismiss(); });
  let selfEligible = false, machineReview = false, selfDecisionStatus = "AwaitingApproval";
  const selfDecisions = [];
  await selfReview.route("**/api/v1/runs/r0", (route) => route.fulfill({ json: {
    ...runs[0], status: selfDecisionStatus, requestedBy: machineReview ? "kubernetes-manifest" : "fixture-user",
    capabilities: { approve: selfEligible, selfApprove: selfEligible, requestReview: machineReview && !selfEligible },
  } }));
  await selfReview.route("**/api/v1/runs/r0/approve", async (route) => {
    assert.equal(route.request().headers()["x-csrf-token"], "fixture-only");
    selfDecisions.push(route.request().postDataJSON());
    selfDecisionStatus = "Approved";
    await route.fulfill({ json: { ...runs[0], status: "Approved" } });
  });
  await selfReview.goto(`${base}/stacks/s0`);
  await selfReview.waitForFunction(() => !document.getElementById("refresh-detail").disabled);
  assert.equal(await selfReview.locator("#approve").isDisabled(), true, "ordinary requester cannot approve own plan");
  assert.equal(selfDecisions.length, 0);
  for (const machine of [false, true]) {
    selfEligible = true; machineReview = machine; selfDecisionStatus = "AwaitingApproval";
    await selfReview.reload();
    await selfReview.waitForFunction(() => !document.getElementById("approve").disabled);
    assert.equal(await selfReview.locator("#request-review").isVisible(), false);
    assert.match(await selfReview.locator("#review-status").textContent(), /Self approval is permitted/);
    await selfReview.locator("#approve").click();
    assert.equal(selfDecisions.length, machine ? 1 : 0, "self approval requires explicit inline confirmation");
    await selfReview.locator("#confirm-decision").click();
    await selfReview.waitForFunction(() => document.getElementById("decision-panel").classList.contains("hidden"));
  }
  assert.deepEqual(selfDecisions, Array.from({ length: 2 }, () => ({ planDigest: "f".repeat(64), reason: "" })));
  assert.deepEqual(nativeDialogs, []);
  await selfReview.close();
  assert.deepEqual(errors, []);
  assert.deepEqual(cspErrors, []);
  assert.deepEqual(mutations, []);
  console.log("Synthetic fixture browser acceptance passed: navigation, paging, source, audit, administration load/save/conflict, modules, docs, mobile, exact-plan confirmation and scoped self approval.");
} finally {
  if (browser) await browser.close();
  await new Promise((resolve) => server.close(resolve));
}
