#!/usr/bin/env node
// Read-only acceptance against the actual embedded documentation handler.
import assert from "node:assert/strict";
import { createRequire } from "node:module";

const require = createRequire(import.meta.url);
const { chromium, webkit } = require("./platform/node_modules/playwright");
const base = new URL(process.env.PLATFORM_URL || "http://127.0.0.1:18080").origin;
const browserName = process.env.PLATFORM_DOCS_BROWSER || "chromium";
const browserType = { chromium, webkit }[browserName];
assert(browserType, "PLATFORM_DOCS_BROWSER must be chromium or webkit");
const browser = await browserType.launch({ headless: true });
try {
  const context = await browser.newContext({ viewport: { width: 1440, height: 1000 } });
  const page = await context.newPage();
  const errors = [], external = [], mutations = [];
  page.on("pageerror", (error) => errors.push(error.message));
  page.on("console", (message) => { if (message.type() === "error") errors.push(message.text()); });
  page.on("request", (request) => {
    if (new URL(request.url()).origin !== base) external.push(request.url());
    if (!["GET", "HEAD"].includes(request.method())) mutations.push(request.method());
  });
  const response = await page.goto(`${base}/docs`);
  assert.equal(response.status(), 200);
  assert(!response.headers()["content-security-policy"].includes("unsafe-"));
  const pages = await page.getByRole("navigation", { name: "Documentation", exact: true })
    .locator("a").evaluateAll((links) => links.map((link) => ({ path: link.getAttribute("href"), title: link.textContent })));
  assert.equal(pages.length, 12);
  for (const item of pages) {
    const response = await page.goto(base + item.path);
    assert.equal(response.status(), 200, item.path);
    assert.equal(await page.locator("h1").textContent(), item.title);
    assert.doesNotMatch(await page.locator("body").innerText(),
      /k3d-mycluster|infrakube-(?:search|catalog)|127\.0\.0\.1:(?:18080|15556)|\.local\/platform\/credentials\.json|platform-lab\.py|cache\.local\.small|Lab walkthrough|\b(?:Alice|Bob)\b/,
      `${item.path}: product documentation must not assume a particular deployment`);
    assert.equal(await page.locator('[aria-current="page"]:visible').count(), 1);
    assert.equal(await page.locator('[aria-current="page"]:visible').getAttribute("href"), item.path);
    const spacing = await page.evaluate(() => ({
      whiteSpace: getComputedStyle(document.body).whiteSpace,
      headerTop: document.querySelector(".docs-header").getBoundingClientRect().top,
      headerHeight: document.querySelector(".docs-header").getBoundingClientRect().height,
      headingTop: document.querySelector("h1").getBoundingClientRect().top,
      firstNavigationTop: document.querySelector(".docs-sidebar li a").getBoundingClientRect().top,
    }));
    assert.equal(spacing.whiteSpace, "normal", `${item.path}: HTML indentation must not become page whitespace`);
    assert(spacing.headerTop <= 1 && spacing.headerHeight <= 90, `${item.path}: compact page header`);
    assert(spacing.headingTop <= 200, `${item.path}: article must start near the top`);
    assert(spacing.firstNavigationTop <= 180, `${item.path}: navigation must align with the article`);
    assert.equal(await page.getByRole("navigation", { name: "On this page", exact: true }).isVisible(), true);
    assert.equal(await page.evaluate(() => {
      const links = [...document.querySelectorAll('a[href^="#"]')];
      return links.every((link) => document.getElementById(link.getAttribute("href").slice(1)));
    }), true, `${item.path}: section anchors`);
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true, item.path);
    assert.equal(await page.locator("script").count(), 0, "Documentation must remain usable without JavaScript");
  }
  await page.goto(`${base}/docs`);
  await page.getByRole("navigation", { name: "Documentation", exact: true }).getByRole("link", { name: "Your first infrastructure change", exact: true }).click();
  await page.waitForURL("**/docs/tutorials/first-change");
  assert.match(await page.locator("#docs-content").textContent(), /Make one reversible change in a sandbox/);
  assert.equal(await page.locator("tbody tr").count(), 3);
  await page.getByRole("navigation", { name: "On this page", exact: true }).getByRole("link", { name: "Review and apply", exact: true }).click();
  assert.equal(new URL(page.url()).hash, "#review-and-apply");
  assert(await page.locator("#review-and-apply").evaluate((element) => element.getBoundingClientRect().top >= 0));
  await page.getByRole("navigation", { name: "Previous and next pages", exact: true }).getByRole("link", { name: /Next/ }).click();
  await page.waitForURL("**/docs/guides/manifests");
  await page.goBack();
  await page.getByRole("heading", { name: "Your first infrastructure change", exact: true }).waitFor();
  await page.goto(`${base}/docs/tutorials/lab`);
  await page.waitForURL("**/docs/tutorials/first-change");
  await page.setViewportSize({ width: 390, height: 844 });
  for (const item of pages) {
    await page.goto(base + item.path);
    const menu = page.locator(".docs-sidebar details");
    assert.equal(await menu.getAttribute("open"), null);
    assert.equal(await page.getByRole("navigation", { name: "Documentation", exact: true }).isVisible(), false);
    assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true, `${item.path}: mobile`);
    assert(await page.locator("#docs-content").evaluate((element) => {
      const rect = element.getBoundingClientRect();
      return rect.width > 250 && rect.left >= 0 && rect.right <= innerWidth;
    }), `${item.path}: mobile article width`);
    await menu.locator("summary").click();
    assert.equal(await page.getByRole("navigation", { name: "Documentation", exact: true }).isVisible(), true);
  }
  await page.goto(`${base}/docs`);
  // Safari's default macOS keyboard settings include links with Option+Tab.
  await page.keyboard.press(browserName === "webkit" && process.platform === "darwin" ? "Alt+Tab" : "Tab");
  assert.equal(await page.locator(".docs-skip").evaluate((element) => element === document.activeElement), true);
  await page.keyboard.press("Enter");
  assert.equal(await page.locator("#docs-content").evaluate((element) => element === document.activeElement), true);
  assert.deepEqual(errors, []);
  assert.deepEqual(external, []);
  assert.deepEqual(mutations, []);
  await context.close();
  console.log(`Embedded documentation acceptance passed (${browserName}): 12 task-oriented pages, separate CLI/TUI guides, compact spacing, navigation/history, section links, sandbox tutorial, mobile menus/layout, keyboard access, strict CSP and no external requests or mutations.`);
} finally {
  await browser.close();
}
