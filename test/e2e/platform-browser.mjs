#!/usr/bin/env node
// Real, read-only acceptance. No stack/run creation or decision APIs are called.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { createRequire } from "node:module";
import { chmod, mkdir, readFile, rm, stat, writeFile } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
process.chdir(root);
const args = new Set(process.argv.slice(2));
for (const arg of args) {
  if (!["--devices-only", "--dashboard-only", "--refresh-tokens"].includes(arg)) {
    throw new Error("Supported flags: --devices-only, --dashboard-only, --refresh-tokens");
  }
}
assert(!(args.has("--devices-only") && args.has("--dashboard-only")), "Choose at most one acceptance mode.");
const base = new URL(process.env.PLATFORM_URL || "http://127.0.0.1:18080").origin;
const issuer = (process.env.INFRAKUBE_ISSUER || "http://127.0.0.1:15556/realms/infrakube").replace(/\/+$/, "");
const clientID = process.env.INFRAKUBE_CLIENT_ID || "infrakube";
const users = (process.env.PLATFORM_USERS || "alice,bob,viewer,admin,outsider").split(",").filter(Boolean);
assert(users.every((user) => /^[a-z][a-z0-9_-]*$/.test(user)), "Invalid acceptance username.");
const local = path.join(root, ".local/platform");
const tokenDir = path.join(local, "tokens");
const screenshots = path.join(local, "screenshots");
const profiles = path.join(local, "browser-profiles");
const binary = path.join(local, "infractl-browser-acceptance");
const require = createRequire(import.meta.url);
let playwright;
for (const location of [
  process.env.PLAYWRIGHT_MODULE_PATH,
  "./platform/node_modules/playwright",
].filter(Boolean)) {
  try { playwright = require(location); break; } catch (_) { /* Try the declared dependency next. */ }
}
assert(playwright?.chromium, "Install the declared Playwright dependency with npm ci --prefix test/e2e/platform.");

const results = [];
let stage = "initializing";
let deniedStackID = process.env.PLATFORM_DENIED_STACK || "";
const check = (condition, message) => {
  if (!condition) {
    const error = new Error(message);
    error.acceptanceMessage = message;
    throw error;
  }
};
const delay = (milliseconds) => new Promise((resolve) => setTimeout(resolve, milliseconds));
function localOrigin(raw, label) {
  const u = new URL(raw);
  check(!u.username && !u.password && !u.search && !u.hash, `${label} cannot contain credentials, query, or fragment.`);
  const loopback = ["127.0.0.1", "localhost", "[::1]"].includes(u.hostname);
  check(u.protocol === "https:" || (u.protocol === "http:" && loopback), `${label} HTTP is limited to loopback.`);
  return u;
}
const platformURL = localOrigin(base, "Platform URL");
const issuerURL = localOrigin(issuer, "Issuer URL");

async function privateDir(dir) {
  await mkdir(dir, { recursive: true, mode: 0o700 });
  await chmod(dir, 0o700);
}
async function privateFile(file, content) {
  await writeFile(file, content, { mode: 0o600 });
  await chmod(file, 0o600);
}
async function request(url, options = {}) {
  const response = await fetch(url, { ...options, redirect: "error", signal: AbortSignal.timeout(45000) });
  return response;
}
async function withContext(user, purpose, action) {
  const dir = path.join(profiles, `${process.pid}-${user}-${purpose}`);
  await privateDir(dir);
  let context;
  try {
    context = await playwright.chromium.launchPersistentContext(dir, {
      headless: true, viewport: { width: 1440, height: 1000 },
      acceptDownloads: false, serviceWorkers: "block",
    });
    context.setDefaultTimeout(20000);
    // Keep automated reads below the API's 3/sec identity budget; 429s still fail.
    let readQueue = Promise.resolve();
    let lastRead = 0;
    await context.route(`${base}/api/v1/**`, async (route) => {
      if (["GET", "HEAD"].includes(route.request().method())) {
        readQueue = readQueue.then(async () => {
          await delay(Math.max(0, lastRead + 400 - Date.now()));
          lastRead = Date.now();
        });
        await readQueue;
      }
      await route.continue();
    });
    return await action(context, context.pages()[0] || await context.newPage());
  } finally {
    if (context) await context.close();
    await rm(dir, { recursive: true, force: true });
  }
}
async function fillIdentity(page, username, password) {
  check(new URL(page.url()).origin === issuerURL.origin, "Refusing to fill credentials outside the issuer origin.");
  await page.locator("#username").fill(username);
  try {
    await page.locator("#password").fill(password);
  } catch (_) {
    // Playwright's default fill diagnostic can include the supplied value.
    throw new Error("Could not fill the private identity password field.");
  }
  await page.locator("#kc-login").click();
}
async function captureSafeForm(page, username, purpose) {
  const controls = await page.evaluate(() => ({
    path: location.pathname,
    title: document.title,
    fields: [...document.querySelectorAll("input")].map((input) => ({ id: input.id, name: input.name, type: input.type })),
    buttons: [...document.querySelectorAll("button,input[type=submit]")].map((button) => ({ id: button.id, name: button.name, label: button.tagName === "INPUT" ? button.value : button.textContent })),
    headings: [...document.querySelectorAll("h1,h2")].map((heading) => heading.textContent),
    invalidCredentials: /invalid username or password/i.test(document.body.textContent),
  }));
  await privateFile(path.join(local, `${purpose}-form-diagnostic.json`), JSON.stringify(controls, null, 2) + "\n");
  await page.screenshot({ path: path.join(screenshots, `${username}-${purpose}-diagnostic.png`), fullPage: true });
}
async function authorizeDevice(page, instructions, username, password) {
  check(new URL(instructions.verificationUri).origin === issuerURL.origin, "Device verification changed issuer origin.");
  await page.goto(instructions.verificationUri, { waitUntil: "domcontentloaded" });
  for (let step = 0; step < 100; step++) {
    check(new URL(page.url()).origin === issuerURL.origin, "Device authorization left the issuer origin.");
    if (await page.locator("#username").isVisible().catch(() => false)) {
      await fillIdentity(page, username, password);
    } else {
      const code = page.locator('#device_user_code, #user_code, input[name="user_code"], input[name="userCode"]').first();
      if (await code.isVisible().catch(() => false)) {
        await code.fill(instructions.userCode);
        await page.locator('#kc-login, input[type="submit"], button[type="submit"]').first().click();
      } else {
        const accepted = page.getByText(/successfully.*(logged|authorized|linked)|you may.*close|device.*success|authorization.*complete/i).first();
        if (await accepted.isVisible().catch(() => false)) return;
        const approve = page.locator('input[name="accept"], button[name="accept"], #kc-oauth-grant #kc-login').first();
        if (await approve.isVisible().catch(() => false)) {
          await approve.click();
        } else {
          const confirm = page.getByRole("button", { name: /^(yes|confirm|allow access|allow|continue)$/i }).first();
          if (await confirm.isVisible().catch(() => false)) await confirm.click();
        }
      }
    }
    await delay(300);
  }
  await captureSafeForm(page, username, "device");
  check(false, "Device authorization did not reach confirmation; sanitized form metadata is in .local/platform/device-form-diagnostic.json.");
}

function command(commandArgs, options = {}) {
  const child = spawn(options.executable || binary, commandArgs, {
    cwd: root, stdio: ["ignore", "pipe", "pipe"],
    env: { ...process.env, INFRAKUBE_TOKEN: "", INFRAKUBE_ISSUER: issuer, INFRAKUBE_CLIENT_ID: clientID },
  });
  let stdout = "";
  let stderr = "";
  let pending = "";
  let instructionResolve;
  let instructionReject;
  const instructions = new Promise((resolve, reject) => {
    instructionResolve = resolve;
    instructionReject = reject;
  });
  // Commands without authorization instructions should not produce unhandled rejections.
  instructions.catch(() => {});
  const timeout = setTimeout(() => child.kill("SIGTERM"), options.timeout || 180000);
  child.stdout.on("data", (chunk) => { stdout += chunk; });
  child.stderr.on("data", (chunk) => {
    stderr += chunk;
    pending += chunk;
    const lines = pending.split("\n");
    pending = lines.pop();
    for (const line of lines) {
      try {
        const event = JSON.parse(line);
        if (event.status === "authorization_pending") instructionResolve(event);
      } catch (_) { /* Compiler diagnostics are not credentials and are not printed. */ }
    }
  });
  const done = new Promise((resolve, reject) => {
    child.on("error", () => {
      clearTimeout(timeout);
      instructionReject(new Error("Could not start the client command."));
      reject(new Error("Could not start the client command."));
    });
    child.on("close", (code) => {
      clearTimeout(timeout);
      const error = new Error("CLI exited before device authorization instructions were available.");
      try {
        const failure = JSON.parse(stderr.trim().split("\n").at(-1));
        if (failure.error === "OIDC client rejected scopes: assign openid profile email groups to the public client") {
          error.acceptanceMessage = failure.error;
        }
      } catch (_) { /* Never echo an unrecognized provider/client response. */ }
      instructionReject(error);
      resolve({ code, stdout, stderr });
    });
  });
  return { child, instructions, done };
}
function clientArgs(tokenFile) {
  const flags = ["--url", base, "--config", tokenFile, "--json"];
  if (platformURL.protocol === "http:" || issuerURL.protocol === "http:") flags.push("--allow-http");
  return flags;
}
async function saveTokenJSON(user, token) {
  const payload = JSON.parse(Buffer.from(token.split(".")[1], "base64url").toString("utf8"));
  await privateFile(path.join(tokenDir, `${user}.json`), JSON.stringify({
    id_token: token, token_type: "Bearer", issuer: payload.iss, subject: payload.sub,
    expires_at: new Date(payload.exp * 1000).toISOString(),
    cli_config: `.local/platform/tokens/${user}.token`,
  }, null, 2) + "\n");
}
async function validToken(user) {
  try {
    const file = path.join(tokenDir, `${user}.token`);
    const info = await stat(file);
    check((info.mode & 0o077) === 0, "Existing token file is not private.");
    const token = (await readFile(file, "utf8")).trim();
    const response = await request(`${base}/api/v1/me`, { headers: { Authorization: `Bearer ${token}` } });
    if (response.status !== 200) return false;
    await saveTokenJSON(user, token);
    return true;
  } catch (_) { return false; }
}

async function knownAuthorizedStack() {
  if (deniedStackID) return deniedStackID;
  for (const user of ["alice", "admin", "bob", "viewer"]) {
    try {
      const token = (await readFile(path.join(tokenDir, `${user}.token`), "utf8")).trim();
      const response = await request(`${base}/api/v1/stacks`, { headers: { Authorization: `Bearer ${token}` } });
      if (!response.ok) continue;
      const stacks = await response.json();
      if (Array.isArray(stacks) && stacks[0]?.id) {
        deniedStackID = stacks[0].id;
        return deniedStackID;
      }
    } catch (_) { /* Another authorized user may have a current scoped token. */ }
  }
  check(false, "Outsider denial needs a known authorized stack; include alice/admin or set PLATFORM_DENIED_STACK.");
}

async function verifyCLIScope(username, tokenFile) {
  const listing = await command([...clientArgs(tokenFile), "stacks", "list"]).done;
  if (username !== "outsider") {
    check(listing.code === 0 && Array.isArray(JSON.parse(listing.stdout)), `Live CLI stack listing failed for ${username}.`);
    return;
  }
  let denied;
  try { denied = JSON.parse(listing.stderr.trim().split("\n").at(-1)); } catch (_) { /* Fail below. */ }
  const emptyFleet = listing.code === 0 && Array.isArray(JSON.parse(listing.stdout)) && JSON.parse(listing.stdout).length === 0;
  check(emptyFleet || (listing.code !== 0 && denied?.error?.includes("403")), "Authenticated outsider unexpectedly received CLI fleet resources.");
  const knownID = await knownAuthorizedStack();
  const detail = await command([...clientArgs(tokenFile), "stacks", "get", knownID]).done;
  let detailError;
  try { detailError = JSON.parse(detail.stderr.trim().split("\n").at(-1)); } catch (_) { /* Fail below. */ }
  check(detail.code !== 0 && /API (403|404):/.test(detailError?.error || ""), "Authenticated outsider was not denied a known CLI stack.");
}

async function deviceAcceptance(username, password) {
  stage = `device login for ${username}`;
  const tokenFile = path.join(tokenDir, `${username}.token`);
  if (!args.has("--refresh-tokens") && await validToken(username)) {
    await verifyCLIScope(username, tokenFile);
    results.push({ user: username, device: "reused verified token" });
    return;
  }
  await rm(tokenFile, { force: true });
  await rm(path.join(tokenDir, `${username}.json`), { force: true });
  const login = command([...clientArgs(tokenFile), "login", "--issuer", issuer, "--client-id", clientID]);
  try {
    stage = `device instructions for ${username}`;
    const instructions = await login.instructions;
    stage = `device browser authorization for ${username}`;
    await withContext(username, "device", async (_, page) => {
      await authorizeDevice(page, instructions, username, password);
    });
    const outcome = await login.done;
    if (username === "outsider" && outcome.code !== 0) {
      let failure;
      try { failure = JSON.parse(outcome.stderr.trim().split("\n").at(-1)); } catch (_) { /* Fail below. */ }
      check(failure?.error?.includes("403"), "Outsider device login failed for a reason other than scoped API denial.");
      check(!(await stat(tokenFile).catch(() => null)), "Denied CLI login must not persist a token.");
      results.push({ user: username, device: "real IdP authorization; platform denied token persistence" });
      return;
    }
    check(outcome.code === 0, `CLI device login failed for ${username}.`);
    const identity = JSON.parse(outcome.stdout);
    check(Boolean(identity.subject), `CLI identity missing for ${username}.`);
    const info = await stat(tokenFile);
    check((info.mode & 0o077) === 0, `CLI token is not private for ${username}.`);
    const token = (await readFile(tokenFile, "utf8")).trim();
    check(!outcome.stdout.includes(token) && !outcome.stderr.includes(token), "CLI emitted a private token.");
    await saveTokenJSON(username, token);
    // Invoke the actual CLI against live scoped data, without printing responses.
    await verifyCLIScope(username, tokenFile);
    results.push({ user: username, device: "verified", tokenFile: `.local/platform/tokens/${username}.json` });
  } finally {
    if (login.child.exitCode === null && login.child.signalCode === null) {
      login.child.kill("SIGTERM");
      await login.done;
    }
  }
}

async function sharedLinkAcceptance(username, password, destination = "/stacks/catalog-cache?tab=source") {
  const administration = destination === "/admin";
  stage = `fresh shared-link OIDC login for ${username}`;
  await withContext(username, "shared-link", async (context, page) => {
    const pageErrors = [], cspErrors = [], unexpectedConsole = [], mutations = [], forbiddenHeaders = [];
    const diagnostics = [];
    let phase = "before login";
    const unauthenticatedPaths = new Set(["/api/v1/me", "/api/v1/stacks/catalog-cache", "/api/v1/stacks/catalog-cache/runs"]);
    const safeMessage = (message) => String(message).replace(/https?:\/\/[^\s"'<>]+/g, (raw) => {
      try { const url = new URL(raw); return url.origin + url.pathname; } catch (_) { return "[URL removed]"; }
    }).replace(/\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b/g, "[token removed]");
    page.on("pageerror", (error) => {
      pageErrors.push("uncaught JavaScript error");
      diagnostics.push({ phase, kind: "pageerror", message: safeMessage(error.message) });
    });
    page.on("console", (event) => {
      if (new URL(page.url()).origin !== base || event.type() !== "error") return;
      const location = event.location().url;
      const path = location ? new URL(location).pathname : "";
      diagnostics.push({ phase, kind: "console", message: safeMessage(event.text()), path });
      if (/content security policy|violat.*policy|refused to (execute|load|connect)/i.test(event.text())) cspErrors.push("CSP violation");
      else if (!(phase === "before login" && unauthenticatedPaths.has(path) && /status of 401\b/.test(event.text()))) unexpectedConsole.push("unexpected console error");
    });
    page.on("response", (response) => {
      const url = new URL(response.url());
      if (url.origin === base && response.status() >= 400) diagnostics.push({ phase, kind: "response", path: url.pathname, status: response.status(), retryAfter: response.headers()["retry-after"] || "" });
    });
    page.on("request", (req) => {
      const url = new URL(req.url());
      if (url.origin !== base || !url.pathname.startsWith("/api/v1/")) return;
      if (!["GET", "HEAD", "OPTIONS"].includes(req.method())) mutations.push("unexpected API mutation");
      const headers = req.headers();
      if (headers.authorization || headers["x-actor"] || headers["x-infrakube-actor"]) forbiddenHeaders.push("unsafe auth header");
    });
    check((await context.cookies(base)).length === 0, "Shared-link regression did not start with a fresh browser session.");
    await page.goto(`${base}${destination}#ignored-fragment`, { waitUntil: "domcontentloaded" });
    const signIn = page.locator("#login");
    await page.waitForFunction(() => ["Not signed in", "Session expired"].includes(document.getElementById("identity")?.textContent));
    await signIn.waitFor({ state: "visible" });
    if (!administration) {
      await page.waitForFunction(() => !document.getElementById("refresh-detail").disabled &&
        document.getElementById("stack-name")?.textContent === "Stack context unavailable");
    }
    const loginURL = new URL(await signIn.getAttribute("href"), base);
    check(loginURL.origin === base && loginURL.pathname === "/auth/login", "Shared-link sign-in left the platform login endpoint.");
    check(loginURL.searchParams.get("returnTo") === destination && loginURL.hash === "", "Shared-link sign-in lost its route/query or included the ignored fragment.");
    await signIn.click();
    await page.waitForURL((url) => url.origin === issuerURL.origin, { timeout: 45000 });
    await fillIdentity(page, username, password);
    await page.waitForURL((url) => url.origin === base && url.pathname + url.search === destination && url.hash === "", { timeout: 45000 });
    phase = "after login";
    if (administration) {
      await page.locator("#admin-form").waitFor({ state: "visible" });
      check(await page.locator("#save-admin").isEnabled(), "Administrator login did not restore editable administration.");
    } else {
      await page.locator("#pane-source").waitFor({ state: "visible" });
      await page.waitForFunction(() => document.getElementById("stack-source")?.textContent.includes("Desired configuration"));
      check(await page.locator("#stack-name").textContent() === "catalog-cache", "Shared-link login loaded the wrong stack.");
    }
    check(!(await page.locator("#fleet-view").isVisible()), "Shared-link login returned to fleet instead of the requested page.");
    await privateFile(path.join(local, `${administration ? "admin-return" : "shared-link"}-diagnostic.json`), JSON.stringify(diagnostics, null, 2) + "\n");
    check(pageErrors.length === 0 && cspErrors.length === 0 && unexpectedConsole.length === 0, "Shared-link OIDC flow raised a browser or CSP error.");
    check(mutations.length === 0 && forbiddenHeaders.length === 0, "Shared-link regression sent an unsafe or mutating API request.");
  });
}

async function dashboardAcceptance(username, password) {
  stage = `dashboard login for ${username}`;
  await withContext(username, "dashboard", async (context, page) => {
    const consoleErrors = [];
    const pageErrors = [];
    const cspErrors = [];
    const unauthorizedHeaders = [];
    const unauthorizedMutations = [];
    const inventoryRequests = [];
    const auditRequests = [];
    const capturePage = async (name, fullPage = true) => {
      const file = path.join(screenshots, `${username}-${name}.png`);
      await page.screenshot({ path: file, fullPage });
      await chmod(file, 0o600);
    };
    let recording = false;
    page.on("pageerror", () => { if (recording) pageErrors.push("uncaught JavaScript error"); });
    page.on("console", (event) => {
      if (!recording || event.type() !== "error") return;
      if (/content security policy|violat.*policy|refused to (execute|load|connect)/i.test(event.text())) cspErrors.push("CSP violation");
      else consoleErrors.push({ url: event.location().url, expectedHTTP: /status of (401|403|503)/.test(event.text()) });
    });
    page.on("request", (req) => {
      const u = new URL(req.url());
      if (u.origin !== base || !u.pathname.startsWith("/api/v1/")) return;
      const headers = req.headers();
      if (u.pathname === "/api/v1/stacks" || /\/stacks\/[^/]+\/runs$/.test(u.pathname) || u.pathname === "/api/v1/audit") {
        inventoryRequests.push(u);
        if (u.pathname === "/api/v1/audit") auditRequests.push(u);
      }
      if (headers.authorization || headers["x-actor"] || headers["x-infrakube-actor"]) unauthorizedHeaders.push("unsafe auth header");
      if (!["GET", "HEAD", "OPTIONS"].includes(req.method())) unauthorizedMutations.push("unexpected API mutation");
    });
    await page.goto(`${base}/auth/login`, { waitUntil: "domcontentloaded" });
    if (await page.locator("#username").isVisible().catch(() => false)) await fillIdentity(page, username, password);
    try {
      await page.waitForURL((u) => u.origin === base && u.pathname === "/", { timeout: 45000 });
    } catch (_) {
      await captureSafeForm(page, username, "dashboard-login");
      check(false, `Browser login did not return to the dashboard for ${username}; sanitized form metadata is in .local/platform/dashboard-login-form-diagnostic.json.`);
    }
    await page.waitForFunction(() => {
      const label = document.getElementById("identity")?.textContent || "";
      return label !== "Checking session...";
    });
    const identityResponse = await context.request.get(`${base}/api/v1/me`);
    const inventoryResponse = await context.request.get(`${base}/api/v1/stacks?limit=25&offset=0`);
    if (username === "outsider") {
      const outsiderStacks = inventoryResponse.ok() ? await inventoryResponse.json() : null;
      check(inventoryResponse.status() === 403 || (Array.isArray(outsiderStacks?.items) && outsiderStacks.items.length === 0 && outsiderStacks.total === 0), "Outsider unexpectedly received fleet resources.");
      const knownID = await knownAuthorizedStack();
      const detail = await context.request.get(`${base}/api/v1/stacks/${encodeURIComponent(knownID)}`);
      check([403, 404].includes(detail.status()), "Outsider browser session was not denied a known stack.");
      recording = true;
      await page.reload({ waitUntil: "domcontentloaded" });
      await page.waitForFunction(() => document.getElementById("fleet-updated")?.textContent.startsWith("Fetched") ||
        document.getElementById("fleet-updated")?.textContent === "Fetch failed");
      check(await page.locator("#fleet-body tr").count() === 0, "Outsider dashboard exposed inventory rows.");
      check(pageErrors.length === 0 && cspErrors.length === 0, "Scoped denial raised a JavaScript or CSP error.");
      check(unauthorizedMutations.length === 0 && unauthorizedHeaders.length === 0, "Scoped denial sent an unsafe API request.");
      check(consoleErrors.every((error) => error.expectedHTTP), "Scoped denial raised an unexpected console error.");
      await page.screenshot({ path: path.join(screenshots, `${username}-denied.png`), fullPage: true });
      results.push({ user: username, dashboard: "known stack denied; no fleet resources visible", consoleErrors: 0, cspViolations: 0 });
      return;
    }
    check(identityResponse.ok() && inventoryResponse.ok(), `Authenticated dashboard API failed for ${username}.`);
    const identity = await identityResponse.json();
    const inventory = await inventoryResponse.json();
    const stacks = inventory.items;
    check(identity.subject && Array.isArray(stacks) && stacks.length <= 25 && Number.isInteger(inventory.total), `Invalid identity or inventory for ${username}.`);
    if (!deniedStackID && stacks[0]?.id) deniedStackID = stacks[0].id;
    await page.waitForFunction((count) => document.querySelectorAll("#fleet-body tr").length === count &&
      document.getElementById("fleet-updated")?.textContent.startsWith("Fetched"), stacks.length);
    // Reload with the established session, recording only authenticated traffic.
    recording = true;
    await page.reload({ waitUntil: "domcontentloaded" });
    await page.waitForFunction((count) => document.querySelectorAll("#fleet-body tr").length === count &&
      document.getElementById("fleet-updated")?.textContent.startsWith("Fetched"), stacks.length);
    const response = await context.request.get(base);
    const csp = response.headers()["content-security-policy"] || "";
    check(csp.includes("script-src 'self'") && !csp.includes("unsafe-"), "Dashboard CSP is missing or unsafe.");
    check(await page.evaluate(() => localStorage.length === 0 && sessionStorage.length === 0), "Dashboard stored session credentials in browser storage.");
    const cookies = await context.cookies(base);
    check(cookies.some((cookie) => cookie.httpOnly), "Dashboard did not establish an HttpOnly session cookie.");
    await page.screenshot({ path: path.join(screenshots, `${username}-fleet.png`), fullPage: true });
    const waitFleet = async (action) => {
      const fetched = page.waitForResponse((response) => {
        const url = new URL(response.url());
        return url.pathname === "/api/v1/stacks" && url.searchParams.has("limit");
      });
      await action();
      const response = await fetched;
      check(response.ok(), "Bounded inventory filter request failed.");
      const data = await response.json();
      await page.waitForFunction((count) => document.querySelectorAll("#fleet-body tr").length === count &&
        !document.getElementById("refresh").disabled, data.items.length);
      return data;
    };
    if (stacks.length) {
      stage = `fleet filters and stack context for ${username}`;
      const stack = stacks[0];
      const waitStackLoaded = () => page.waitForFunction((name) =>
        document.getElementById("stack-name")?.textContent === name &&
        !document.getElementById("refresh-detail").disabled, stack.name || stack.id);
      if (stack.team) await waitFleet(async () => { await page.locator("#team").fill(stack.team); await page.locator("#team").press("Tab"); });
      if (stack.environment) await waitFleet(async () => { await page.locator("#environment").fill(stack.environment); await page.locator("#environment").press("Tab"); });
      const filtered = await waitFleet(() => page.locator("#search").fill(stack.name || stack.id));
      check(filtered.items.every((s) => (!stack.team || s.team === stack.team) && (!stack.environment || s.environment === stack.environment)), "Server filtering returned resources outside selected filters.");
      const filteredURL = page.url();
      const selectedHref = await page.locator("#fleet-body .stack-link").first().getAttribute("href");
      check(selectedHref?.startsWith("/stacks/"), "Stack navigation is not a real deep link.");
      await waitFleet(() => page.locator("#search").fill("acceptance-no-stack-matches-42fbb1"));
      check(await page.locator("#fleet-body tr").count() === 0, "Search did not produce the real empty state.");
      check(await page.locator("#fleet-state").isVisible(), "Filtered empty state was not visible.");
      await waitFleet(() => page.locator("#clear-filters").click());
      check(await page.locator("#fleet-body tr").count() === stacks.length, "Clearing filters did not restore inventory.");
      await page.locator("#fleet-body .stack-link").first().click();
      await page.waitForURL((url) => url.pathname === `/stacks/${encodeURIComponent(stack.id)}`);
      await page.waitForFunction(() => {
        const name = document.getElementById("stack-name")?.textContent;
        return name && name !== "Loading stack context...";
      });
      check(await page.locator("#stack-name").textContent() === (stack.name || stack.id), "Stack selection did not load the real resource.");
      check(!(await page.locator("#fleet-view").isVisible()), "Stack page must completely hide fleet inventory.");
      await waitStackLoaded();
      check(auditRequests.length === 0, "Stack loading prefetched admin audit evidence.");
      await page.reload({ waitUntil: "domcontentloaded" });
      await waitStackLoaded();
      check(!(await page.locator("#fleet-view").isVisible()), "Deep-link refresh exposed fleet inventory.");
      check(await page.locator("#technical-details, #switch-user").count() === 0, "Global technical footer or redundant account control remained.");
      check(!(await page.locator("#run-context").isVisible()), "Run diagnostics should remain in Logs, not the default plan view.");
      check(await page.locator("#run-workspace").isVisible(), "Plan controls were not available inside the run workspace.");
      await capturePage("overview");
      const selectedRun = await page.locator("#run-picker-toggle").getAttribute("data-run-id");
      if (username === "admin" && selectedRun) {
        await page.locator("#run-picker-toggle").click();
        await page.locator("#run-picker-panel").waitFor({ state: "visible" });
        check(await page.locator("#run-list time[datetime]").count() > 0, "Plan choices lacked actual run datetimes.");
        await capturePage("plan-picker");
        await page.locator("#run-before").fill("2000-01-01T00:00:00");
        const datedResponse = page.waitForResponse((response) => {
          const url = new URL(response.url());
          return url.pathname === `/api/v1/stacks/${encodeURIComponent(stack.id)}/runs` && url.searchParams.has("before");
        });
        await page.locator("#run-filter button[type=submit]").click();
        const dated = await datedResponse;
        check(dated.ok(), "The live date-filtered plan lookup failed.");
        const datedPage = await dated.json();
        check(datedPage.total === 0 && datedPage.items.length === 0 && datedPage.latestRun, "Empty date lookup lost the real latest-plan identity.");
        await waitStackLoaded();
        check(await page.locator("#run-picker-toggle").getAttribute("data-run-id") === selectedRun, "Date filtering silently changed the displayed real plan.");
        check((await page.locator("#run-picker-state").textContent()).includes("No runs on or before"), "Empty date lookup lacked an explicit result.");
        await page.locator("#clear-run-before").click();
        await waitStackLoaded();
        await page.locator("#close-run-picker").click();
      }
      if (selectedRun) {
        const runResponse = await context.request.get(`${base}/api/v1/runs/${encodeURIComponent(selectedRun)}`);
        check(runResponse.ok(), "Selected plan was unavailable to the authenticated reader.");
        const run = await runResponse.json();
        check(run.kind === "plan", "The default plan view selected an automatic drift check.");
        if (run.status === "AwaitingApproval") {
          check(await page.locator("#run-summary").evaluate((el) => el.classList.contains("info") && !el.classList.contains("warn")),
            "Routine independent approval was presented as a warning.");
        }
        if (run.planDigest) {
          const evidenceResponse = await context.request.get(`${base}/api/v1/runs/${encodeURIComponent(selectedRun)}/plan`);
          check(evidenceResponse.ok(), "The real saved plan inventory could not be read.");
          const evidence = await evidenceResponse.json();
          check(evidence.runId === selectedRun && evidence.planDigest === run.planDigest, "Saved plan evidence did not match the selected run.");
          const output = await page.locator("#plan-output").textContent();
          check(output.includes("SAVED INFRASTRUCTURE PLAN") && output.includes(`${evidence.resourceCount} resources evaluated`), "The saved plan was not visibly identified.");
          if (evidence.unchangedResources.length) await page.locator("#include-unchanged").check();
          for (const address of evidence.unchangedResources) {
            await page.locator("#change-search").fill(address);
            check(await page.locator("#change-list button").evaluateAll((buttons, expected) => buttons.some((button) => button.title === expected), address), "Saved plan omitted an evaluated unchanged resource.");
          }
          for (const change of run.changes || []) {
            await page.locator("#change-search").fill(change.address);
            check(await page.locator("#change-list button").evaluateAll((buttons, expected) => buttons.some((button) => button.title === expected), change.address), "Saved plan omitted a changed resource.");
          }
          await page.locator("#change-search").fill("");
          check(evidence.publishedPlan?.resource_changes.length === evidence.resourceCount, "Saved plan omitted its published resource JSON.");
          await page.getByRole("switch", { name: "Raw plan", exact: true }).check();
          check(await page.locator("#raw-plan").isVisible() && !(await page.locator("#change-review").isVisible()), "Whole-plan raw view did not replace the resource navigator.");
          await page.locator("#raw-plan summary", { hasText: "JSON" }).click();
          const rawPlan = JSON.parse(await page.getByLabel("Published plan JSON").textContent());
          check(JSON.stringify(rawPlan) === JSON.stringify(evidence.publishedPlan), "Raw plan did not match this run's published evidence.");
          if (username === "admin") await capturePage("raw-plan");
          await page.getByRole("switch", { name: "Raw plan", exact: true }).uncheck();
          if (evidence.resourceCount) {
            await page.locator("#include-unchanged").check();
            await page.locator("#change-list button").first().click();
            const selectedAddress = await page.locator('#change-list button[aria-pressed="true"]').getAttribute("title");
            await page.getByRole("switch", { name: "Raw resource", exact: true }).check();
            await page.locator("#changes summary", { hasText: "JSON" }).click();
            const rawResource = JSON.parse(await page.getByLabel("Published resource JSON").textContent());
            check(rawResource.address === selectedAddress, "Raw resource displayed another resource instance.");
            if (username === "admin") await capturePage("raw-resource");
            await page.getByRole("switch", { name: "Raw resource", exact: true }).uncheck();
          }
          check(await page.locator("#digests, #analyze, #purpose").count() === 0, "Run hashes or suspended AI controls remain.");
        }
        check(await page.locator("#source-location a[href='https://github.com/GalleyBytes/infrakube']").count() === 1,
          "The project repository link was not visible beside the manifest.");
        check((await page.locator("#source-location").textContent()).includes("not Git-backed"),
          "Local lab source was incorrectly presented as a Git-backed deployment.");
        await page.locator("#run-picker-toggle").click();
        await page.locator(`#run-list a[href*="run=${encodeURIComponent(selectedRun)}"]`).click();
        await waitStackLoaded();
        check(new URL(page.url()).searchParams.get("run") === selectedRun, "Explicit selected run was not pinned in URL.");
        await page.reload({ waitUntil: "domcontentloaded" });
        await waitStackLoaded();
        check(await page.locator("#run-picker-toggle").getAttribute("data-run-id") === selectedRun, "Refresh reset the explicitly selected run.");
      }
      await page.locator("#tab-source").click();
      await page.locator("#pane-source").waitFor({ state: "visible" });
      await page.waitForFunction(() => !document.getElementById("stack-source")?.textContent.includes("Loading actual"));
      await waitStackLoaded();
      check(await page.locator("#pane-source").isVisible(), "Manifest and source route did not open.");
      check(!(await page.locator("#run-workspace").isVisible()), "Run controls cluttered the Manifest view.");
      check(await page.locator("#current-context-heading").textContent() === "Current manifest", "Manifest view did not identify current state.");
      check(new URL(page.url()).searchParams.get("tab") === "source", "Source tab was not encoded in URL.");
      check((await page.locator("#stack-source").textContent()).includes("Desired configuration") ||
        (await page.locator("#stack-source").textContent()).includes("Source unavailable"), "Source context lacked real evidence or an explicit unavailable state.");
      await capturePage("source");
      await page.locator("#tab-changes").click();
      await page.locator("#pane-changes").waitFor({ state: "visible" });
      await waitStackLoaded();
      check(await page.locator("#pane-changes").isVisible(), "Changes and policy view did not open.");
      await capturePage("changes");
      await page.locator("#tab-execution").click();
      await page.locator("#logs").waitFor({ state: "visible" });
      check(await page.locator("#logs").isVisible(), "Execution log panel did not open.");
      for (const kind of ["drift", "plan"]) {
        await page.locator(`#kind-${kind}`).click();
        await waitStackLoaded();
        check(new URL(page.url()).searchParams.get("tab") === "logs" && await page.locator("#pane-execution").isVisible(),
          "Changing the run type navigated away from Logs.");
        check(await page.locator("#tab-changes").textContent() === (kind === "drift" ? "Drift" : "Plan"), "The run-content tab label did not match the selected type.");
        check(!new URL(page.url()).searchParams.has("run"), "Changing run type retained an incompatible run pin.");
      }
      await capturePage("logs");
      await page.locator("#tab-insights").click();
      await page.locator("#pane-insights").waitFor({ state: "visible" });
      check(!(await page.locator("#run-workspace").isVisible()), "Run controls cluttered the Insights view.");
      stage = `metrics for ${username}`;
      const metricsResponse = page.waitForResponse((r) => new URL(r.url()).pathname === `/api/v1/stacks/${encodeURIComponent(stack.id)}/metrics`);
      await page.locator("#load-metrics").click();
      const metrics = await metricsResponse;
      check([200, 503].includes(metrics.status()), "Metrics failed with an unexpected response status.");
      await page.waitForFunction(() => !document.getElementById("load-metrics").disabled);
      const metricsText = await page.locator("#metrics-result").textContent();
      check(!metricsText.includes("Loading metrics"), "Metrics loading state did not resolve.");
      check(metricsText.includes("Integration response") || metricsText.includes("Metrics unavailable"), "Metrics lacked real source/unavailable evidence.");
      await page.screenshot({ path: path.join(screenshots, `${username}-context.png`), fullPage: true });
      await page.goto(filteredURL, { waitUntil: "domcontentloaded" });
      await page.locator("#fleet-body .stack-link").first().waitFor();
      await page.locator("#fleet-body .stack-link").first().click();
      await waitStackLoaded();
      await page.goBack({ waitUntil: "domcontentloaded" });
      check(page.url() === filteredURL, "Browser back did not restore fleet filter URL.");
      await page.goForward({ waitUntil: "domcontentloaded" });
      await waitStackLoaded();
      check(!(await page.locator("#fleet-view").isVisible()), "Browser forward did not restore standalone stack page.");
      if (username === "admin") {
        const other = stacks.find((item) => item.id !== stack.id);
        if (other) {
          await page.goto(`${base}/stacks/${encodeURIComponent(other.id)}`, { waitUntil: "domcontentloaded" });
          await page.waitForFunction((name) => document.getElementById("stack-name")?.textContent === name &&
            !document.getElementById("refresh-detail").disabled, other.name || other.id);
          await capturePage("alternate-overview");
        }
        await page.setViewportSize({ width: 390, height: 844 });
        check(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), "Live stack page overflowed the mobile viewport.");
        await capturePage("mobile-overview");
        await page.setViewportSize({ width: 1440, height: 1000 });
      }
    }
    await page.locator("#nav-modules").click();
    stage = `module catalog for ${username}`;
    await page.waitForFunction(() => !document.getElementById("refresh-modules").disabled);
    check(!((await page.locator("#module-list").textContent()) || "").includes("Loading module catalog"), "Module catalog remained loading.");
    const moduleLink = page.locator("#module-list h2 a").first();
    if (await moduleLink.count()) {
      await moduleLink.click();
      await page.waitForFunction(() => !document.getElementById("module-detail")?.textContent.includes("Loading published"));
      check(await page.locator("#module-view").isVisible(), "Module detail route did not open.");
      check((await page.locator("#module-detail h2").allTextContents()).includes("Source"), "Module page lacked real source context.");
      await capturePage("module");
      const moduleName = new URL(page.url()).pathname.split("/").at(-1);
      const detailResponse = await context.request.get(`${base}/api/v1/modules/${moduleName}`);
      check(detailResponse.ok(), "Module capabilities could not be verified.");
      const detail = await detailResponse.json();
      if (detail.capabilities?.configurePolicy === true) {
        await page.locator("#module-admin-form").waitFor({ state: "visible" });
        check(await page.locator("#module-admin-link").isVisible(), "Module administration link was missing.");
        check((await page.locator("#module-admin-fields").textContent()).includes("Global safeguards always apply"), "Module policy did not identify global safeguards.");
        check(await page.locator("#module-owner-groups").isEnabled() === !!detail.capabilities.managePermissions, "Module permission controls did not match server capabilities.");
        check(await page.locator("#module-editor-groups").isEnabled() === !!detail.capabilities.managePermissions, "Editor delegation control was incorrectly exposed.");
        await page.locator("#module-admin-link").click();
        await page.locator("#module-administration summary").click();
        await capturePage("module-administration");
        await page.setViewportSize({ width: 390, height: 844 });
        check(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), "Module administration overflowed the mobile viewport.");
        await capturePage("module-administration-mobile");
        await page.setViewportSize({ width: 1440, height: 1000 });
      } else {
        check(!(await page.locator("#module-admin-link").isVisible()), "Unauthorized module administration navigation was exposed.");
        check(!(await page.locator("#module-administration").isVisible()), "Unauthorized module settings form was exposed.");
        const denied = await context.request.get(`${base}/api/v1/modules/${moduleName}/settings`);
        check(denied.status() === 403, "Undelegated user could read module policy settings.");
      }
    }
    if (identity.capabilities?.audit === true) {
      await page.locator("#nav-audit").click();
      stage = `audit view for ${username}`;
      await page.waitForFunction(() => !document.getElementById("refresh-audit").disabled);
      check(!((await page.locator("#audit-list").textContent()) || "").includes("Loading audit evidence"), "Audit view remained loading.");
      const eventJSON = page.locator("#audit-list .audit-entry details").first();
      if (await eventJSON.count()) {
        await eventJSON.locator("summary").click();
        await eventJSON.locator("pre").waitFor({ state: "visible" });
      }
      await capturePage("audit", false);
    } else {
      check(!(await page.locator("#nav-audit").isVisible()), "Non-admin audit navigation was exposed.");
      check(auditRequests.length === 0, "Non-admin browser requested audit evidence.");
    }
    if (identity.capabilities?.adminSettings === true) {
      stage = `administration controls for ${username}`;
      await page.locator("#nav-admin").click();
      await page.locator("#admin-form").waitFor({ state: "visible" });
      check(await page.locator("#admin-bindings .admin-row").count() > 0, "Administrator group bindings were not displayed.");
      check(await page.locator("#admin-bindings .protected-binding").count() > 0, "Bootstrap administrator protection was not identified.");
      check((await page.locator("#policy-modules").inputValue()).includes("redis"), "Approved module policy was not displayed.");
      check(await page.locator("#save-admin").isEnabled(), "Administrator settings could not be edited.");
      check((await page.locator("#admin-revision").textContent()).includes("Revision"), "Administrator settings lacked a concurrency revision.");
      await capturePage("administration");
    } else {
      check(!(await page.locator("#nav-admin").isVisible()), "Non-platform administrator saw global settings navigation.");
      const settings = await context.request.get(`${base}/api/v1/admin/settings`);
      check(settings.status() === 403, "Non-platform administrator accessed global authorization settings.");
    }
    await page.locator("#nav-guide").click();
    await page.waitForFunction(() => !document.getElementById("guide-content")?.textContent.includes("Loading the published"));
    check((await page.locator("#guide-content").textContent()).includes("CLI / TUI"), "Workspace guide lacked client instructions.");
    const guideText = await page.locator("#guide-content").textContent();
    check(!/\/Users\/|\/home\/|Meaning of ~\//.test(guideText), "Shared guide published server home-directory paths.");
    check(guideText.includes("infractl configure"), "Shared guide lacked portable client setup.");
    await capturePage("guide");
    const docsPromise = context.waitForEvent("page");
    await page.locator("#nav-docs").click();
    const docs = await docsPromise;
    await docs.getByRole("heading", { name: "Introduction", exact: true }).waitFor();
    await docs.locator("#docs-architecture").click();
    await docs.locator("svg").first().waitFor({ state: "visible" });
    await docs.screenshot({ path: path.join(screenshots, `${username}-architecture.png`), fullPage: true });
    await chmod(path.join(screenshots, `${username}-architecture.png`), 0o600);
    await docs.close();
    check(await page.locator("iframe").count() === 0, "Architecture remained embedded in the dashboard.");
    check(inventoryRequests.every((url) => {
      const limit = Number(url.searchParams.get("limit"));
      return url.searchParams.has("offset") && limit >= 1 && limit <= 100;
    }), "Browser made an unbounded inventory, run history, or audit request.");
    check(pageErrors.length === 0, "Dashboard raised an uncaught JavaScript exception.");
    check(cspErrors.length === 0, "Dashboard raised a CSP violation.");
    check(unauthorizedHeaders.length === 0, "Dashboard sent a forbidden bearer or actor header.");
    check(unauthorizedMutations.length === 0, "Read-only acceptance attempted an API mutation.");
    const unexpected = consoleErrors.filter((error) => !error.expectedHTTP);
    check(unexpected.length === 0, "Dashboard produced an unexpected browser console error.");
    results.push({ user: username, dashboard: "verified", stacks: stacks.length, consoleErrors: unexpected.length, cspViolations: cspErrors.length });
  });
}

async function sessionSwitchAcceptance(credentials) {
  stage = "real sign-out and identity switching";
  await withContext("admin", "session-switch", async (context, page) => {
    const chooseAccount = async () => {
      await page.locator("#username, #reset-login").first().waitFor({ state: "visible" });
      if (await page.locator("#reset-login").isVisible()) {
        await page.locator("#reset-login").click();
      }
      await page.locator("#username").waitFor({ state: "visible" });
    };
    const signedIn = async (username) => {
      await page.waitForURL((url) => url.origin === base && url.pathname === "/");
      await page.waitForFunction((name) => document.getElementById("identity")?.textContent === name &&
        !document.getElementById("refresh").disabled, username);
      const response = await context.request.get(`${base}/api/v1/me`);
      check(response.ok(), "Switched browser identity was not authenticated.");
      const identity = await response.json();
      check(identity.username === username, "Identity switching displayed the wrong verified username.");
      return identity.subject;
    };
    await page.goto(`${base}/auth/login`, { waitUntil: "domcontentloaded" });
    await fillIdentity(page, "admin", credentials.users.admin);
    const adminSubject = await signedIn("admin");
    const old = (await context.cookies(base)).find((cookie) => cookie.name === "infrakube_session");
    check(old?.httpOnly, "Missing browser session before sign-out.");
    await page.locator("#logout").click();
    await page.waitForURL((url) => url.origin === base && url.searchParams.get("signedOut") === "1");
    check(!(await context.cookies(base)).some((cookie) => cookie.name === "infrakube_session"), "Sign-out did not remove the platform session cookie.");
    const replay = await context.request.get(`${base}/api/v1/me`, { headers: { Cookie: `${old.name}=${old.value}` } });
    check(replay.status() === 401, "The server accepted a revoked session cookie after sign-out.");
    await page.waitForFunction(() => document.getElementById("identity")?.textContent === "Not signed in");
    await page.locator("#login").click();
    try {
      await chooseAccount();
    } catch (_) {
      await captureSafeForm(page, "admin", "session-switch");
      check(false, "Fresh sign-in did not offer an identity field; sanitized metadata is in .local/platform/session-switch-form-diagnostic.json.");
    }
    await fillIdentity(page, "bob", credentials.users.bob);
    const bobSubject = await signedIn("bob");
    check(bobSubject !== adminSubject, "Sign-in silently reused the former administrator identity.");
    await page.locator("#logout").click();
    await page.waitForURL((url) => url.origin === base && url.searchParams.get("signedOut") === "1");
    await page.waitForFunction(() => document.getElementById("identity")?.textContent === "Not signed in");
    await page.locator("#login").click();
    await chooseAccount();
    await fillIdentity(page, "alice", credentials.users.alice);
    const aliceSubject = await signedIn("alice");
    check(aliceSubject !== bobSubject && aliceSubject !== adminSubject, "Sign-out and sign-in retained a previous subject.");
    results.push({ user: "admin-bob-alice", sessionSwitch: "sign-out cleared cookie and revoked replay; sign-out/sign-in changed verified identities without a Switch user control" });
  });
}

async function main() {
  await privateDir(local);
  await privateDir(tokenDir);
  await privateDir(screenshots);
  await privateDir(profiles);
  // One readiness check, never a service-start or endpoint polling loop.
  stage = "platform readiness check";
  const health = await request(`${base}/healthz`);
  check(health.ok, "Platform health check is not ready.");
  stage = "OIDC discovery readiness check";
  const discovery = await request(`${issuer}/.well-known/openid-configuration`);
  check(discovery.ok, "OIDC discovery is not ready.");
  const info = await stat(path.join(local, "credentials.json"));
  check((info.mode & 0o077) === 0, "Credential file must be mode 0600.");
  const credentials = JSON.parse(await readFile(path.join(local, "credentials.json"), "utf8"));
  check(users.every((user) => typeof credentials.users?.[user] === "string"), "Acceptance credentials are missing a requested user.");
  if (!args.has("--dashboard-only")) {
    const build = await command(["build", "-o", binary, "./cmd/infractl"], { executable: "go", timeout: 180000 }).done;
    check(build.code === 0, "Could not build the CLI acceptance binary.");
  }
  for (const user of users) {
    if (!args.has("--dashboard-only")) await deviceAcceptance(user, credentials.users[user]);
    if (!args.has("--devices-only")) {
      await dashboardAcceptance(user, credentials.users[user]);
      if (user === "admin") {
        await sharedLinkAcceptance(user, credentials.users[user]);
        await sharedLinkAcceptance(user, credentials.users[user], "/admin");
        const result = results.find((entry) => entry.user === user && entry.dashboard === "verified");
        result.sharedLink = "fresh OIDC login restored stack source and administration routes; fragments ignored";
      }
    }
  }
  if (!args.has("--devices-only") && ["admin", "bob", "alice"].every((user) => users.includes(user))) {
    await sessionSwitchAcceptance(credentials);
  }
  await privateFile(path.join(local, "browser-acceptance.json"), JSON.stringify({
    timestamp: new Date().toISOString(), base, issuer, results,
    tokenFormat: "JSON files contain id_token, token_type, issuer, subject, expires_at, cli_config. Adjacent .token files contain the raw ID token and newline for infractl --config.",
  }, null, 2) + "\n");
  console.log(`Read-only acceptance passed for ${users.join(", ")}.`);
  console.log("Evidence: .local/platform/browser-acceptance.json and .local/platform/screenshots/");
  console.log("Tokens: private .local/platform/tokens/USER.json and native CLI USER.token files.");
}

main().catch((error) => {
  // Never dump provider/client bodies, credential values, or Playwright fill logs.
  const frame = String(error.stack || "").split("\n").find((line) => /platform-browser\.mjs:\d+:\d+/.test(line));
  const location = frame?.match(/platform-browser\.mjs:\d+:\d+/)?.[0] || "no harness frame";
  console.error(`Platform acceptance failed during ${stage}: ${error.acceptanceMessage || `browser or harness operation failed (${error.name}, ${location})`}`);
  process.exitCode = 1;
});
