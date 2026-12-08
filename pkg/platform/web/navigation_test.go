package web

import (
	"bytes"
	"context"
	"os/exec"
	"testing"
	"time"
)

// The fake DOM models links, delegated clicks, history, and URL state instead of
// calling implementation-private functions. Every API request is validated.
const dashboardHarness = `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const app = require("node:fs").readFileSync(0, "utf8");
const settle = () => new Promise(setImmediate);
async function dashboard(overrides = {}, subject = "operator", options = {}) {
  const elements = new Map(), requests = [], mutations = [], documentEvents = {}, windowEvents = {};
  const historyEntries = [options.path || "/"];
  let historyIndex = 0;
  const nativeDialog = () => { throw new Error("Browser-native dialogs are not allowed"); };
  const window = { location: new URL(historyEntries[0], "https://workspace.test"),
    confirm: nativeDialog, alert: nativeDialog, prompt: nativeDialog, scrollTo() {},
    addEventListener: (name, fn) => { windowEvents[name] = fn; } };
  function setURL(href) {
    window.location = new URL(href, window.location);
    window.location.assign = (destination) => { options.redirected = destination; };
  }
  setURL(historyEntries[0]);
  window.history = {
    pushState: (_, __, href) => { historyEntries.splice(++historyIndex); historyEntries.push(href); setURL(href); },
    replaceState: (_, __, href) => { historyEntries[historyIndex] = href; setURL(href); },
    back: async () => { if (historyIndex) { setURL(historyEntries[--historyIndex]); await windowEvents.popstate(); } },
    forward: async () => { if (historyIndex + 1 < historyEntries.length) { setURL(historyEntries[++historyIndex]); await windowEvents.popstate(); } },
  };
  class Element {
    constructor(text = "", value = "") {
      this._text = String(text); this.value = value; this.children = []; this.events = {}; this.attributes = {}; this.dataset = {};
      const classes = new Set();
      this.classList = {
        add: (name) => classes.add(name), remove: (name) => classes.delete(name), contains: (name) => classes.has(name),
        toggle: (name, enabled) => { if (enabled === undefined ? !classes.has(name) : enabled) classes.add(name); else classes.delete(name); },
      };
    }
    get textContent() { return this._text + this.children.map((c) => c.textContent).join(""); }
    set textContent(value) { this._text = String(value); this.children = []; }
    get href() { return new URL(this.attributes.href, window.location).href; }
    get target() { return this.attributes.target || ""; }
    addEventListener(name, fn) { this.events[name] = fn; }
    replaceChildren(...children) { this.children = children; this._text = ""; children.forEach((c) => { c.parent = this; }); }
    append(...children) { this.children.push(...children); children.forEach((c) => { c.parent = this; }); }
    setAttribute(name, value) { this.attributes[name] = String(value); }
    getAttribute(name) { return this.attributes[name] ?? null; }
    hasAttribute(name) { return name in this.attributes; }
    removeAttribute(name) { delete this.attributes[name]; }
    closest(selector) { return this.attributes.href ? this : this.parent?.closest(selector); }
    focus() {}
    scrollIntoView() {}
    async fire(name, extra = {}) {
      const event = { target: this, button: 0, defaultPrevented: false,
        preventDefault() { this.defaultPrevented = true; }, ...extra };
      if (this.events[name]) await this.events[name](event);
      if (documentEvents[name] && !event.defaultPrevented) await documentEvents[name](event);
      await settle();
      return event;
    }
  }
  const element = (id) => {
    if (!elements.has(id)) elements.set(id, new Element());
    return elements.get(id);
  };
  const tabs = ["context", "source", "changes", "execution", "insights", "evidence"].map((name) => {
    const el = element("tab-" + name); el.dataset.tab = name; return el;
  });
  const stack = { id: "s", name: "cache", latestRun: "r", module: "redis", ...options.stack };
  let run = { id: "r", stackId: "s", kind: "plan", status: "AwaitingApproval",
    requestedBy: "kubernetes-manifest", planDigest: "a".repeat(64), changes: [], ...overrides };
  const envelope = (items, query) => {
    const limit = Number(query.get("limit")), offset = Number(query.get("offset"));
    assert(limit >= 1 && limit <= 100, "bounded API limit is required");
    assert(Number.isSafeInteger(offset) && offset >= 0);
    return { items: items.slice(offset, offset + limit), total: items.length, limit, offset, hasMore: offset + limit < items.length };
  };
  const sandbox = {
    URL, URLSearchParams, document: { getElementById: element, createElement: () => new Element(),
      querySelectorAll: (selector) => {
        assert.equal(selector, "[data-tab]", "model new selectors explicitly instead of returning unrelated tabs");
        return tabs;
      }, addEventListener: (name, fn) => { documentEvents[name] = fn; } },
    Option: Element, AbortController, AbortSignal, setTimeout, clearTimeout, window,
    navigator: { clipboard: { writeText: async (value) => { options.copied = value; } } },
    fetch: async (url, init) => {
      requests.push({ url, method: init.method });
      let data, status = 200;
      const parsed = new URL(url, window.location);
      const path = parsed.pathname, query = parsed.searchParams;
      if (init.method !== "GET") mutations.push({ url, body: init.body ? JSON.parse(init.body) : null, headers: init.headers });
      const custom = options.response ? await options.response(url, init) : undefined;
      if (custom) { data = custom.data; status = custom.status || 200; }
      else if (init.method === "POST") {
        if (path === "/auth/logout") status = 204;
        if (url.endsWith("/request-review")) run = { ...run, reviewRequestedBy: subject, reviewRequestedAt: "2026-12-03T00:00:00Z" };
        data = run;
      } else if (path === "/api/v1/me") data = { subject, csrfToken: "bound-csrf", capabilities: { audit: options.admin === true, adminSettings: options.settingsAdmin === true } };
      else if (path === "/api/v1/stacks") data = envelope(options.stacks || [stack], query);
      else if (path === "/api/v1/stacks/s") data = stack;
      else if (path === "/api/v1/stacks/s/runs") {
        const runs = (options.runs || [run]).filter((item) => !query.get("kind") || (item.kind || "plan") === query.get("kind"));
        const filtered = runs.filter((item) => !query.get("before") || new Date(item.createdAt) <= new Date(query.get("before")));
        data = { ...envelope(filtered, query), latestRun: runs[0]?.id || "" };
      }
      else if (path === "/api/v1/runs/r") data = run;
      else if (path === "/api/v1/runs/r/logs") data = { lines: ["Actual execution output"] };
      else if (/^\/api\/v1\/runs\/[^/]+\/plan$/.test(path)) {
        const id = path.split("/")[4];
        const selected = (options.runs || []).find((item) => item.id === id) || run;
        data = { runId: id, planDigest: selected.planDigest, resourceCount: 1, unchangedResources: ["redis.cache"] };
      }
      else if (path === "/api/v1/audit") data = envelope(options.audit || [], query);
      else if (path === "/api/v1/stacks/s/source") data = options.source || {
        ownership: "git", summary: "Edit published Helm values; Argo renders the Catalog.",
        locations: [{ label: "Helm values", location: "deploy/lab/values.yaml", url: "javascript:alert(1)" }],
        manifest: { language: "yaml", content: "kind: Catalog\nmetadata:\n  name: cache" }, module: { name: "redis", release: "v1" },
        actions: [{ label: "Legacy command", command: "infractl tui", description: "Legacy tutorial" }] };
      else if (path === "/api/v1/modules") data = [{ name: "redis", release: "v1", description: "Curated Redis module" }];
      else if (path === "/api/v1/modules/redis") data = { name: "redis", release: "v1", description: "Curated Redis module", documentation: "Actual module documentation", inputs: { size: "1" },
        source: { kind: "published", location: "modules/redis", revision: "v1" }, files: [{ name: "main.tf", language: "hcl", content: "resource \"redis\" \"cache\" {}", digest: "actual-file-digest" }] };
      else if (path === "/api/v1/workspace") data = { title: "Test workspace", mode: "MVP", description: "Published workflow", locations: [], workflow: [{ title: "Edit source", description: "Change Helm values" }], clients: { binary: "infractl", commands: [{ label: "Open TUI", command: "infractl tui" }] }, limitations: ["No production deployment automation"] };
      else throw new Error("Unexpected API endpoint: " + path);
      return { ok: status < 400, status, text: async () => JSON.stringify(data) };
    },
  };
  vm.runInNewContext(app, sandbox);
  await settle(); await settle();
  return { element, mutations, requests, window, options, settle, link: (href) => {
    const el = new Element(); el.setAttribute("href", href); return el;
  } };
}
`

func runDashboardScript(t *testing.T, script string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is needed for dashboard behavioral regressions")
	}
	app, err := assets.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "-e", dashboardHarness+script)
	cmd.Stdin = bytes.NewReader(app)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dashboard behavior: %v\n%s", err, output)
	}
}

func TestStandaloneNavigationAndBoundedPages(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  const d = await dashboard({}, "operator", { path: "/?search=cache&team=infra&environment=dev&limit=25&offset=25", stacks: Array.from({ length: 60 }, (_, i) => ({ id: i === 25 ? "s" : String(i), name: "cache-" + i })) });
  assert.equal(d.element("fleet-body").children.length, 25);
  assert.equal(d.element("count-total").textContent, "60");
  assert.match(d.requests[1].url, /limit=25&offset=25/);
  assert.match(d.requests[1].url, /search=cache&team=infra&environment=dev/);
  const stackLink = d.element("fleet-body").children[0].children[0].children[0];
  assert.match(stackLink.getAttribute("href"), /^\/stacks\/s\?/);
  const modified = await stackLink.fire("click", { ctrlKey: true });
  assert.equal(modified.defaultPrevented, false);
  assert.equal(d.window.location.pathname, "/");
  await stackLink.fire("click");
  assert.equal(d.window.location.pathname, "/stacks/s");
  assert.equal(d.element("fleet-view").classList.contains("hidden"), true);
  assert.equal(d.element("detail").classList.contains("hidden"), false);
  assert.match(d.requests.find((r) => r.url.includes("/runs?")).url, /limit=25&offset=0/);
  assert(!d.requests.some((r) => r.url.includes("/audit")), "audit must never be prefetched");
  await d.window.history.back();
  assert.equal(d.window.location.search, "?search=cache&team=infra&environment=dev&limit=25&offset=25");
  assert.equal(d.element("fleet-view").classList.contains("hidden"), false);
  assert.equal(d.element("detail").classList.contains("hidden"), true);
  await d.window.history.forward();
  assert.equal(d.window.location.pathname, "/stacks/s");
  assert.equal(d.element("fleet-view").classList.contains("hidden"), true);
  const deep = await dashboard({}, "operator", { path: "/stacks/s?run=missing&tab=logs&runOffset=25" });
  assert.equal(deep.element("fleet-view").classList.contains("hidden"), true);
  assert.equal(deep.element("approve").disabled, true, "missing explicit run must not fall back to latest");
  assert(deep.requests.some((r) => r.url === "/api/v1/runs/missing"));
  assert(!deep.requests.some((r) => r.url === "/api/v1/runs/r"));
  assert.equal(deep.element("run-selection").textContent, "Historical");
  assert.equal(deep.element("run-selection").getAttribute("title"), "missing");
  assert.match(deep.element("run-summary").textContent, /Run unavailable/);
  assert.match(deep.requests.find((r) => r.url.includes("/runs?")).url, /offset=25/);
  const paged = await dashboard({}, "operator", { stacks: Array.from({ length: 60 }, (_, i) => ({ id: String(i) })) });
  await paged.element("fleet-pagination").children[2].fire("click");
  assert.equal(paged.window.location.search, "?offset=25");
  assert.match(paged.requests.at(-1).url, /limit=25&offset=25/);
  paged.element("search").value = "new query";
  await paged.element("search").fire("input");
  await new Promise((resolve) => setTimeout(resolve, 300));
  assert.match(paged.requests.at(-1).url, /search=new\+query/);
  assert.match(paged.requests.at(-1).url, /offset=0/);
  const unknown = await dashboard({}, "operator", { path: "/not-a-route" });
  assert.equal(unknown.element("not-found-view").classList.contains("hidden"), false);
  assert.equal(unknown.requests.length, 1);
  const bounded = await dashboard({}, "operator", { path: "/?limit=500&offset=-1" });
  assert.match(bounded.requests.at(-1).url, /limit=100&offset=0/, "URL limits are bounded before contacting the backend");
  const failed = await dashboard({}, "operator", { response: (url) => url.startsWith("/api/v1/stacks?") ? { status: 503, data: { error: "inventory unavailable" } } : undefined });
  assert.equal(failed.element("fleet-body").children.length, 0);
  assert.equal(failed.element("refresh").disabled, false);
  assert.match(failed.element("fleet-state").textContent, /inventory unavailable/);
  const keyboard = await dashboard({}, "operator", { path: "/stacks/s" });
  await keyboard.element("tab-context").fire("keydown", { key: "End" });
  assert.equal(keyboard.window.location.search, "?tab=insights", "keyboard navigation must skip hidden admin tab");
  assert(!keyboard.requests.some((r) => r.url.includes("/audit")));
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestExplicitAuditAndPublishedSources(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  const viewer = await dashboard({}, "operator", { path: "/audit" });
  assert.equal(viewer.element("nav-audit").classList.contains("hidden"), true);
  assert(!viewer.requests.some((r) => r.url.includes("/audit")));
  const events = Array.from({ length: 30 }, (_, i) => ({ sequence: i, action: "run.approved", actor: "admin", stackId: "s", detail: { reason: "Exact plan" } }));
  const admin = await dashboard({}, "admin", { path: "/stacks/s", admin: true, audit: events });
  assert(!admin.requests.some((r) => r.url.includes("/audit")), "admin audit is also lazy");
  await admin.element("tab-evidence").fire("click");
  assert(admin.requests.some((r) => /\/audit\?limit=25&offset=0&stack=s/.test(r.url)));
  assert.equal(admin.element("stack-audit").children.length, 25);
  const event = admin.element("stack-audit").children[0].children[1];
  assert.match(event.children[0].textContent, /Run Approved/);
  assert.match(event.children.at(-1).textContent, /"reason": "Exact plan"/);
  await admin.element("stack-audit-pagination").children[2].fire("click");
  assert.match(admin.window.location.search, /auditOffset=25/);
  assert.equal(admin.element("stack-audit").children.length, 5);
  assert(admin.requests.some((r) => /\/audit\?limit=25&offset=25&stack=s/.test(r.url)));
  await admin.link("/audit?action=run.approved&actor=admin&search=Exact").fire("click");
  assert(admin.requests.some((r) => /action=run.approved&actor=admin&search=Exact/.test(r.url)));
  await admin.element("audit-pagination").children[2].fire("click");
  assert.match(admin.window.location.search, /action=run.approved&actor=admin&search=Exact&offset=25/);
  assert.equal(admin.element("audit-list").children.length, 5);
  const denied = await dashboard({}, "admin", { path: "/stacks/s?tab=audit", admin: true,
    response: (url) => url.startsWith("/api/v1/audit?") ? { status: 403, data: { error: "forbidden" } } : undefined });
  assert.match(denied.element("stack-audit").textContent, /not granted for this stack/);
  assert.match(denied.element("logs").textContent, /Actual execution output/);
  const source = await dashboard({}, "operator", { path: "/stacks/s?tab=source" });
  assert.match(source.element("stack-source").textContent, /kind: Catalog/);
  assert.match(source.element("stack-source").textContent, /deploy\/lab\/values.yaml/);
  assert(!source.element("stack-source").textContent.includes("Open published source"), "unsafe published URL must not become a link");
  assert.equal(source.element("pane-source").classList.contains("hidden"), false);
  const unavailable = await dashboard({}, "operator", { path: "/stacks/s?tab=source",
    response: (url) => url.endsWith("/source") ? { status: 503, data: { error: "source callback unavailable" } } : undefined });
  assert.match(unavailable.element("stack-source").textContent, /Source unavailable/);
  assert(!unavailable.element("stack-source").textContent.includes("kind: Catalog"));
  const module = await dashboard({}, "operator", { path: "/modules/redis" });
  assert.match(module.element("module-detail").textContent, /resource "redis" "cache"/);
  assert.match(module.element("module-detail").textContent, /Actual module documentation/);
  assert.match(module.element("module-detail").textContent, /modules\/redis/);
  const sourceHeading = source.element("stack-source").children[0].children[0];
  await sourceHeading.children[1].children[0].fire("click");
  assert.match(source.options.copied, /kind: Catalog/);
  assert(!source.requests.some((r) => r.url === "/api/v1/workspace"));
  assert(!source.element("stack-source").textContent.includes("infractl"));
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestUnauthenticatedSignInPreservesDeepLinkWithoutFragment(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  for (const path of ["/stacks/s?run=r&tab=source#untrusted-fragment", "/modules/redis?tab=source#ignored", "/admin#ignored", "/?search=cache&team=platform"]) {
    const d = await dashboard({}, "operator", { path,
      response: (url) => url === "/api/v1/me" ? { status: 401, data: { error: "sign in required" } } : undefined });
    const destination = new URL(path, "https://workspace.test");
    const login = new URL(d.element("login").getAttribute("href"), destination);
    assert.equal(login.pathname, "/auth/login");
    assert.equal(login.searchParams.get("returnTo"), destination.pathname + destination.search);
    assert.equal(login.hash, "");
    assert.equal(login.searchParams.get("returnTo").includes("#"), false);
    assert.equal(d.element("login").classList.contains("hidden"), false);
    assert.equal(d.element("create-plan").disabled, true, "expired sessions cannot mutate resources");
  }

})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestScanFirstRunStateAndExactDetails(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  for (const [status, reason, heading, action, tab] of [
    ["Stale", "approval expired before execution", "Plan needs refreshing", "View changes", "changes"],
    ["Blocked", "worker outcome requires investigation", "Execution blocked", "Inspect logs", "logs"],
    ["Failed", "provider authentication failed", "Run failed", "Inspect logs", "logs"],
    ["AwaitingApproval", "", "Ready for review", "Review plan", "changes"],
  ]) {
    const d = await dashboard({ status, reason }, "operator", { path: "/stacks/s?run=r" });
    assert.equal(d.element("decision-panel").classList.contains("hidden"), status !== "AwaitingApproval", "only open reviews expose a decision form");
    assert.match(d.element("run-summary").textContent, new RegExp(heading));
    const tone = status === "AwaitingApproval" ? "info" : status === "Failed" ? "bad" : "warn";
    assert.equal(d.element("run-summary").className, "run-summary " + tone, "routine approval is not an error warning");
    if (reason) assert(d.element("run-summary").textContent.includes(reason), "show the actual reported reason");
    const next = d.element("run-summary").children[1];
    if (tab === "logs") {
      assert.equal(next.textContent, action);
      await next.fire("click");
      assert.equal(d.window.location.search, "?run=r&tab=logs", "inspection preserves the exact selected run");
    } else {
      assert.equal(next, undefined, "do not duplicate the plan and manifest navigation with another button");
    }
    assert.equal(d.mutations.length, 0, "a status cue must never retry, request review, or approve");
    d.element("reason").value = "Reviewed exact context";
    await d.element("reason").fire("input");
    if (status !== "AwaitingApproval") {
      assert.equal(d.element("deny").disabled, true, "closed reviews cannot be acted on");
      await d.element("deny").fire("click");
      assert.equal(d.mutations.length, 0, "decision handlers also reject closed reviews");
    }
    assert.equal(d.element("run-pagination").classList.contains("hidden"), true, "single-page history has no dead paging controls");
  }
  const runID = "7e3a9a44-cc8b-401c-a717-1eb2a9fa3fee";
  const run = { id: runID, stackId: "s", kind: "plan", status: "Succeeded", createdAt: "2026-12-03T00:00:00Z", changes: [] };
  const d = await dashboard({}, "operator", { path: "/stacks/s?run=" + runID, stack: { latestRun: runID },
    runs: [run], response: (url) => url === "/api/v1/runs/" + runID ? { data: run }
      : url === "/api/v1/runs/" + runID + "/logs" ? { data: { lines: [] } } : undefined });
  assert.equal(d.element("run-selection").textContent, "Latest");
  assert.equal(d.element("run-selection").getAttribute("title"), runID);
  assert(!d.element("run-picker-toggle").textContent.includes(runID), "default labels are compact");
  assert.match(d.element("run-list").children[0].textContent, /2026/);
  assert(d.element("run-context").textContent.includes(runID), "full identity remains available in run details");
  assert.equal(d.element("context-grid").children.length, 6, "avoid duplicating metadata and module links");
  assert(d.element("stack-details").textContent.includes("Stack ID"), "technical stack metadata is retained");
  const paged = await dashboard({}, "operator", { path: "/stacks/s", runs: Array.from({ length: 30 }, () => run) });
  assert.equal(paged.element("run-pagination").classList.contains("hidden"), false, "multi-page history stays accessible");
  const unavailable = await dashboard({}, "operator", { path: "/stacks/s",
    response: (url) => url === "/api/v1/runs/r" ? { status: 503, data: { error: "run unavailable" } } : undefined });
  assert.match(unavailable.element("run-summary").textContent, /run unavailable/, "run errors remain visible outside collapsed details");
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestRunControlsStayWithPlanAndLogsAndPreserveTheActiveTab(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  const drift = { id: "dr", stackId: "s", kind: "drift", status: "Succeeded", changes: [], createdAt: "2026-12-04T00:00:00Z" };
  const d = await dashboard({}, "operator", {
    path: "/stacks/s?tab=logs&run=r&runOffset=25&runBefore=2030-01-01T00%3A00%3A00Z",
    runs: [{ id: "r", kind: "plan", createdAt: "2026-12-03T00:00:00Z" }, drift],
    response: (url) => url === "/api/v1/runs/dr" ? { data: drift }
      : url === "/api/v1/runs/dr/logs" ? { data: { lines: ["Drift execution output"] } } : undefined,
  });
  assert.equal(d.element("run-workspace").classList.contains("hidden"), false);
  assert.equal(d.element("pane-execution").classList.contains("hidden"), false);
  await d.element("kind-drift").fire("click");
  assert.equal(d.window.location.search, "?tab=logs&kind=drift", "changing kind preserves the view but clears the previous run pin/date/page");
  assert.equal(d.element("pane-execution").classList.contains("hidden"), false);
  assert.equal(d.element("pane-changes").classList.contains("hidden"), true);
  assert.equal(d.element("tab-changes").textContent, "Drift");
  assert.match(d.element("logs").textContent, /Drift execution output/);
  await d.element("kind-plan").fire("click");
  assert.equal(d.window.location.search, "?tab=logs&kind=plan");
  assert.equal(d.element("pane-execution").classList.contains("hidden"), false);
  assert.equal(d.element("tab-changes").textContent, "Plan");
  await d.element("tab-changes").fire("click");
  await d.element("kind-drift").fire("click");
  assert.equal(d.element("pane-changes").classList.contains("hidden"), false);
  assert.equal(d.element("run-workspace").classList.contains("hidden"), false);
  for (const name of ["context", "source", "insights"]) {
    await d.element("tab-" + name).fire("click");
    assert.equal(d.element("run-workspace").classList.contains("hidden"), true, name + " is not a run control surface");
    assert.equal(d.element("run-picker-panel").classList.contains("hidden"), true);
  }
  await d.element("tab-execution").fire("click");
  assert.equal(d.element("run-workspace").classList.contains("hidden"), false);
  assert.equal(d.mutations.length, 0, "browsing kinds and tabs never requests a run or decision");
  for (const kind of ["plan", "drift"]) {
    const posted = [];
    const created = { id: "new-" + kind, stackId: "s", kind, status: "Pending", changes: [] };
    const requested = await dashboard({}, "operator", {
      path: "/stacks/s?tab=logs&run=r",
      response: (url, init) => {
        if (init.method === "POST") {
          assert.equal(url, "/api/v1/stacks/s/runs");
          posted.push(JSON.parse(init.body));
          return { data: created };
        }
        if (url === "/api/v1/runs/" + created.id) return { data: created };
        if (url === "/api/v1/runs/" + created.id + "/logs") return { data: { lines: [] } };
      },
    });
    await requested.element("create-" + kind).fire("click");
    assert.deepEqual(posted, [{ kind }]);
    assert.equal(new URLSearchParams(requested.window.location.search).get("run"), created.id);
    assert.equal(new URLSearchParams(requested.window.location.search).get("tab"), "logs");
    assert.equal(requested.element("pane-execution").classList.contains("hidden"), false, "requesting a run also preserves Logs");
  }
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestHumanFacingOwnershipAndEmptyModuleDefaults(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  for (const [raw, label] of [["git", "Kubernetes manifest"], ["api", "Platform API"], ["custom-owner", "custom-owner"]]) {
    const d = await dashboard({}, "operator", { path: "/stacks/s?tab=source", stack: { ownership: raw },
      source: { ownership: raw, summary: "Actual published source summary", locations: [], manifest: { language: "yaml", content: "kind: Stack" }, actions: [] } });
    const ownership = d.element("context-grid").children.find((el) => el.children[0]?.children[0]?.textContent === "Ownership");
    assert.equal(ownership.children[0].children[1].textContent, label);
    assert.match(d.element("stack-source").textContent, new RegExp("Ownership: " + label));
  }

  const d = await dashboard({}, "operator", { path: "/modules/redis",
    response: (url) => url === "/api/v1/modules/redis" ? { data: { name: "redis", inputs: { blank: "", zero: "0", configured: "small" }, files: [] } } : undefined });
  const defaults = d.element("module-detail").children.find((el) => el.children[0]?.textContent === "Input defaults");
  const table = defaults.children[1];
  assert.equal(table.children[1].children[0].textContent, "blank");
  assert.equal(table.children[1].children[1].textContent, "(empty string)");
  assert.equal(table.children[2].children[1].textContent, "0");
  assert.equal(table.children[3].children[1].textContent, "small");
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestCompactDatedRunLookupDoesNotMislabelFilteredPlansAsLatest(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  const runs = [
    { id: "latest", stackId: "s", kind: "plan", status: "Succeeded", createdAt: "2026-12-03T19:00:00Z", changes: [] },
    { id: "older", stackId: "s", kind: "plan", status: "Failed", createdAt: "2026-12-01T12:15:30Z", changes: [] },
  ];
  const response = (url) => {
    const match = /^\/api\/v1\/runs\/(latest|older)$/.exec(url);
    if (match) return { data: runs.find((run) => run.id === match[1]) };
    if (/\/runs\/(latest|older)\/logs$/.test(url)) return { data: { lines: [] } };
  };
  const d = await dashboard({}, "operator", { path: "/stacks/s?run=older&runBefore=2026-12-02T00%3A00%3A00Z", runs, response });
  assert.equal(d.element("run-list").children.length, 1);
  assert.match(d.element("run-list").textContent, /2026.*Older/);
  assert.match(d.element("run-list").textContent, /Failed/);
  assert.equal(d.element("run-list").children[0].getAttribute("aria-current"), "true");
  assert.equal(d.element("run-selection").textContent, "Historical");
  assert.equal(d.element("detail").classList.contains("historical"), true);
  assert.equal(d.element("run-kind").classList.contains("hidden"), true);
  assert.equal(d.element("run-actions").classList.contains("hidden"), true);
  const beforeActions = d.requests.length;
  for (const action of ["create-plan", "create-drift", "refresh-detail"]) {
    assert.equal(d.element(action).disabled, true, "historical actions are disabled as well as hidden");
    await d.element(action).fire("click");
  }
  assert.equal(d.requests.length, beforeActions, "historical actions must not request current work or reload the run");
  await d.element("tab-execution").fire("click");
  assert.equal(d.element("run-actions").classList.contains("hidden"), true, "historical Logs remain read-only");
  assert.match(d.element("run-picker-toggle").getAttribute("title"), /2026/);
  assert.equal(d.element("run-picker-toggle").getAttribute("data-run-id"), "older");
  assert.equal(d.element("run-picker-toggle").getAttribute("aria-expanded"), "false", "deep links do not auto-open the selector");
  assert(d.requests.some((request) => request.url.includes("before=2026-12-02T00%3A00%3A00Z")));
  const latest = d.element("latest-run").getAttribute("href");
  assert(!latest.includes("runBefore") && !latest.includes("run="), "latest clears the historical date context");
  await d.element("latest-run").fire("click");
  assert.equal(d.element("run-selection").textContent, "Latest");
  assert.equal(d.element("detail").classList.contains("historical"), false);
  assert.equal(d.element("run-kind").classList.contains("hidden"), false);
  assert.equal(d.element("run-actions").classList.contains("hidden"), false);
  for (const action of ["create-plan", "create-drift", "refresh-detail"]) {
    assert.equal(d.element(action).disabled, false, "View latest restores current actions");
  }
  assert.equal(d.element("run-picker-toggle").getAttribute("data-run-id"), "latest");
  d.element("run-before").value = "2026-12-01T23:59:59";
  await d.element("run-filter").fire("submit");
  assert.equal(d.window.location.search.includes("runOffset"), false, "date changes reset page offsets");
  assert.equal(new Date(new URLSearchParams(d.window.location.search).get("runBefore")).getTime(),
    new Date("2026-12-01T23:59:59").getTime(), "local input is converted to an absolute timestamp");
  assert.equal(d.element("run-picker-toggle").getAttribute("data-run-id"), "latest", "filtering choices must not silently switch plans");
  assert.equal(d.mutations.length, 0);
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestRawPlanAndResourceViewsUseOnlySelectedRunEvidence(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  const changes = Array.from({ length: 30 }, (_, i) => ({
    address: 'module.a["east.us"].module.a[0].cache.item' + i,
    actions: i === 1 ? ["delete", "create"] : ["update"],
    before: { size: "small", stable: "published-unchanged" }, after: { size: "large", stable: "published-unchanged" },
  }));
  const resources = changes.map(({ address, actions, before, after }) => ({ address, type: "cache", name: address.split(".").at(-1), change: { actions, before, after } }));
  resources.push({ address: "cache.unchanged", change: { actions: ["no-op"] } });
  const d = await dashboard({ changes }, "operator", { path: "/stacks/s?tab=changes",
    response: (url) => url === "/api/v1/runs/r/plan" ? { data: {
      runId: "r", planDigest: "a".repeat(64), resourceCount: resources.length, unchangedResources: ["cache.unchanged"],
      publishedPlan: { format_version: "1.2", resource_changes: resources },
    } } : undefined,
  });
  assert.equal(d.element("toggle-raw-plan").disabled, false);
  const resourceToggle = () => d.element("changes").children[0].children[1].children[0];
  assert.equal(resourceToggle().getAttribute("role"), "switch");
  resourceToggle().checked = true;
  await resourceToggle().fire("change");
  assert.equal(resourceToggle().checked, true);
  assert.match(d.element("changes").textContent, /Redacted view formatted from saved plan JSON/);
  assert(d.element("changes").textContent.includes(changes[0].address));
  assert(!d.element("changes").textContent.includes(changes[1].address), "resource raw view is limited to the selected instance");
  assert.match(d.element("changes").textContent, /"small" -> "large"/);
  assert.match(d.element("changes").textContent, /published-unchanged/, "JSON preserves published fields hidden by the compact diff");
  await d.element("change-list").children[1].fire("click");
  assert(d.element("changes").textContent.includes(changes[1].address));
  assert.match(d.element("changes").textContent, /-\/\+ resource/, "replacement ordering is visible");
  resourceToggle().checked = false;
  await resourceToggle().fire("change");
  assert.equal(resourceToggle().checked, false);
  assert(!d.element("changes").textContent.includes("published-unchanged"), "returning to the compact diff hides stable fields");
  d.element("change-search").value = "item0";
  await d.element("change-search").fire("input");
  d.element("toggle-raw-plan").checked = true;
  await d.element("toggle-raw-plan").fire("change");
  assert.equal(d.element("change-review").classList.contains("hidden"), true);
  assert.equal(d.element("raw-plan").classList.contains("hidden"), false);
  assert(d.element("raw-plan").textContent.includes(changes[29].address), "whole plan includes filtered and unrendered pages");
  assert.match(d.element("raw-plan").textContent, /cache.unchanged/);
  assert.match(d.element("raw-plan").textContent, /Attribute values were not published/, "unchanged values are not invented");
  d.element("toggle-raw-plan").checked = false;
  await d.element("toggle-raw-plan").fire("change");
  assert.equal(d.element("change-review").classList.contains("hidden"), false);
  assert.equal(d.element("raw-plan").textContent, "", "closing the raw plan releases the large rendered output");
  d.element("toggle-raw-plan").checked = true;
  await d.element("toggle-raw-plan").fire("change");
  await d.element("refresh-detail").fire("click");
  assert.equal(d.element("raw-plan").classList.contains("hidden"), true, "run reload clears raw evidence");
  assert.equal(d.element("toggle-raw-plan").checked, false, "run reload resets the switch to off");
  assert.equal(d.element("raw-plan").textContent, "");
  const missing = await dashboard({ planDigest: "" }, "operator", { path: "/stacks/s" });
  assert.equal(missing.element("toggle-raw-plan").disabled, true, "no fabricated raw plan before planning");
  assert.equal(d.mutations.length, 0, "raw plan review never mutates the selected plan");
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestHistoricalBrowsingShowsOnlyRunEvidence(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  const older = { id: "older", stackId: "s", kind: "plan", status: "Succeeded", changes: [] };
  const d = await dashboard({}, "operator", { path: "/stacks/s?run=older&tab=context",
    response: (url) => url === "/api/v1/runs/older" ? { data: older }
      : url === "/api/v1/runs/older/logs" ? { data: { lines: [] } } : undefined,
  });
  assert.equal(new URLSearchParams(d.window.location.search).get("tab"), "changes", "a historical live-tab deep link opens the saved plan");
  for (const tab of ["context", "source", "insights", "evidence"]) {
    assert.equal(d.element("tab-" + tab).classList.contains("hidden"), true, "history hides stack-level tabs");
  }
  assert(!d.requests.some((r) => r.url.endsWith("/source")), "history must not fetch the live manifest");
  assert.equal(d.element("pane-changes").classList.contains("hidden"), false);
  await d.element("tab-changes").fire("keydown", { key: "ArrowRight" });
  assert.equal(new URLSearchParams(d.window.location.search).get("tab"), "logs");
  await d.element("tab-execution").fire("keydown", { key: "ArrowRight" });
  assert.equal(new URLSearchParams(d.window.location.search).get("tab"), "changes", "keyboard navigation skips hidden live tabs");
  await d.element("tab-changes").fire("click");
  assert.equal(d.element("run-selection").textContent, "Historical");
  await d.element("latest-run").fire("click");
  for (const tab of ["context", "source", "insights"]) {
    assert.equal(d.element("tab-" + tab).classList.contains("hidden"), false, "latest restores live tabs");
  }
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestHistoricalSelectionPreservesTheCurrentTabAfterSwitchingTabs(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  for (const kind of ["plan", "drift"]) {
    for (const initialTab of ["changes", "logs"]) {
      const runs = Array.from({ length: 30 }, (_, i) => ({ id: "r" + i, stackId: "s", kind, status: "Succeeded", changes: [] }));
      const d = await dashboard({}, "operator", { path: "/stacks/s?kind=" + kind + "&tab=" + initialTab, runs,
        response: (url) => {
          const run = runs.find((run) => url === "/api/v1/runs/" + run.id);
          if (run) return { data: run };
          if (url.endsWith("/logs")) return { data: { lines: [] } };
        },
      });
      const selectedTab = initialTab === "changes" ? "logs" : "changes";
      const pane = selectedTab === "logs" ? "execution" : "changes";
      await d.element("tab-" + pane).fire("click");
      const older = d.element("run-list").children[1];
      assert.equal(new URL(older.href).searchParams.get("tab"), selectedTab, "history links reflect the current tab, not the tab at initial load");
      await older.fire("click");
      assert.equal(new URLSearchParams(d.window.location.search).get("run"), "r1");
      assert.equal(new URLSearchParams(d.window.location.search).get("tab"), selectedTab);
      assert.equal(d.element("pane-" + pane).classList.contains("hidden"), false);
      await d.element("tab-" + (initialTab === "logs" ? "execution" : "changes")).fire("click");
      await d.element("latest-run").fire("click");
      assert.equal(new URLSearchParams(d.window.location.search).get("tab"), initialTab, "View latest preserves the current tab too");
      await d.element("tab-" + pane).fire("click");
      await d.element("run-pagination").children[2].fire("click");
      assert.equal(new URLSearchParams(d.window.location.search).get("tab"), selectedTab, "history pagination preserves the current tab");
      assert.equal(new URLSearchParams(d.window.location.search).get("runOffset"), "25");
      assert.equal(d.mutations.length, 0);
    }
  }
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestHistoricalDriftChecksStayReadOnly(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  const runs = ["latest", "older"].map((id) => ({ id, stackId: "s", kind: "drift", status: "Succeeded", changes: [] }));
  const d = await dashboard({}, "operator", { path: "/stacks/s?kind=drift&run=older&tab=logs", runs,
    response: (url) => {
      const run = runs.find((run) => url === "/api/v1/runs/" + run.id);
      if (run) return { data: run };
      if (url.endsWith("/logs")) return { data: { lines: ["Historical drift output"] } };
    },
  });
  assert.equal(d.element("run-selection").textContent, "Historical");
  assert.equal(d.element("run-kind").classList.contains("hidden"), true);
  assert.equal(d.element("run-actions").classList.contains("hidden"), true);
  assert.match(d.element("logs").textContent, /Historical drift output/);
  await d.element("latest-run").fire("click");
  assert.equal(d.element("run-picker-toggle").getAttribute("data-run-id"), "latest");
  assert.equal(d.element("run-actions").classList.contains("hidden"), false);
  assert.equal(d.element("run-kind").classList.contains("hidden"), false);
  assert.equal(d.mutations.length, 0);
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestPlansOpenSeparatelyFromDriftAndExposeManifestSource(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  const d = await dashboard({}, "operator", { path: "/stacks/s", stack: { latestRun: "new-drift" },
    runs: [{ id: "new-drift", kind: "drift" }, { id: "r", kind: "plan", planDigest: "a".repeat(64), changes: [] }],
    source: { ownership: "git", summary: "Edit in Git; CI applies this manifest.",
      repository: { label: "Team repository", kind: "git", url: "https://git.example.org/team/manifests", location: "team/manifests" },
      locations: [{ label: "Production manifest", kind: "git-manifest", location: "production/cache.yaml", revision: "main", url: "https://git.example.org/team/manifests/blob/main/production/cache.yaml" }],
      manifest: { content: "kind: Stack", language: "yaml" } } });
  assert.equal(d.element("run-picker-toggle").getAttribute("data-run-id"), "r", "latest automatic drift must not hide an infrastructure plan");
  assert(d.requests.some((request) => request.url.includes("/runs?") && request.url.includes("kind=plan")));
  assert.match(d.element("plan-output").textContent, /SAVED INFRASTRUCTURE PLAN/);
  assert.match(d.element("plan-output").textContent, /1 unchanged \/ 1 resources evaluated/);
  assert.match(d.element("change-list").textContent, /redis.cache/);
  assert.equal(d.element("run-picker-toggle").getAttribute("aria-expanded"), "false", "plan selection is compact by default");
  assert.match(d.element("plan-output").textContent, /0 to add, 0 to change, 0 to destroy/);
  assert(d.element("source-location").textContent.includes("production/cache.yaml"), "source location is visible without opening another tab");
  assert(d.element("source-location").children.some((child) => child.getAttribute("href") === "https://git.example.org/team/manifests/blob/main/production/cache.yaml"));
  const before = d.requests.length;
  await d.element("tab-context").fire("click");
  await d.element("tab-changes").fire("click");
  assert.equal(d.requests.length, before, "switching already loaded tabs must not reload the stack and flash disabled controls");
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestFocusedResourceReviewPreservesNestedInstancesAndBoundsRendering(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  const modulePath = 'module.fleet["east.us"].module.cache[0].module.cache["repeated"].module.services[1].module.cache["quoted\\".key"]';
  const changes = Array.from({ length: 53 }, (_, i) => ({
    address: modulePath + '.redis.cache["node.' + i + '"]', actions: ["update"],
    before: { size: "small", unchanged: "do not repeat" }, after: { size: "medium", unchanged: "do not repeat" },
  }));
  const d = await dashboard({ changes }, "operator", { path: "/stacks/s" });
  assert.equal(d.element("change-list").children.length, 25);
  const first = d.element("change-list").children[0];
  assert.equal(first.getAttribute("title"), changes[0].address);
  assert.equal(first.children[0].textContent, 'redis.cache["node.0"]');
  assert.equal(first.children[2].textContent, modulePath);
  assert(!d.element("changes").textContent.includes("do not repeat"));
  assert.match(d.element("changes").textContent, /size/);
  assert.match(d.element("changes").textContent, /small/);
  await d.element("change-pagination").children[2].fire("click");
  assert.equal(d.element("change-list").children.length, 25);
  assert.equal(d.element("change-list").children[0].getAttribute("title"), changes[25].address);
  await d.element("change-pagination").children[2].fire("click");
  assert.equal(d.element("change-list").children.length, 3);
  d.element("change-search").value = "node.4";
  await d.element("change-search").fire("input");
  assert.equal(d.element("change-list").children.length, 11);
  assert.match(d.element("change-pagination").textContent, /1-11 of 11/);
  d.element("change-search").value = "does-not-exist";
  await d.element("change-search").fire("input");
  assert.match(d.element("changes").textContent, /No matching resources/);
  d.element("change-search").value = "";
  await d.element("change-search").fire("input");
  assert.equal(d.element("change-list").children.length, 25);
  d.element("include-unchanged").checked = true;
  await d.element("include-unchanged").fire("change");
  assert.match(d.element("change-pagination").textContent, /of 54/);
  assert(!d.element("changes").textContent.includes("a".repeat(64)), "digest remains internal");
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestChangedFieldReviewHandlesMissingNullContainersAndProviderActions(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  const changes = [
    { address: "fixture.update", actions: ["update"],
      before: { equal: { nested: true }, nil: null, removed: "recorded", list: [1, 2], type: {}, empty: {}, long: "old" },
      after: JSON.parse('{"equal":{"nested":true},"nil":"value","added":null,"list":[1,3,4],"type":[],"empty":{},"long":"' + "x".repeat(501) + '","toString":"literal","__proto__":"literal"}') },
    { address: "fixture.create", actions: ["create"], before: null, after: { empty: {}, nil: null } },
    { address: "fixture.delete", actions: ["delete"], before: { list: [] }, after: null },
    { address: "fixture.replace", actions: ["create", "delete"], before: {}, after: {} },
    { address: "fixture.reverse", actions: ["delete", "create"], before: {}, after: {} },
    { address: "fixture.many", actions: ["update"], before: {},
      after: Object.fromEntries(Array.from({ length: 205 }, (_, i) => ["field" + i, i])) },
  ];
  const d = await dashboard({ changes }, "operator", { path: "/stacks/s" });
  const rows = () => d.element("changes").children.find((el) => el.className === "attribute-diff").children[1].children;
  const row = (path) => rows().find((el) => el.children[0].textContent === path);
  assert(!row("equal.nested") && !row("empty"), "unchanged nested values are omitted");
  assert.equal(row("nil").children[1].children[0].textContent, "- null");
  assert.equal(row("added").children[1].children[1].textContent, "+ null");
  assert.match(row("removed").children[1].children[1].textContent, /not in saved preview/);
  assert.equal(row("list[1]").children[1].textContent, "- 2+ 3");
  assert.match(row("list[2]").children[1].textContent, /not in saved preview/);
  assert.equal(row("type").children[1].textContent, "- {}+ []");
  assert.match(row("long").textContent, /View value \(503 characters\)/);
  assert.match(row("toString").textContent, /literal/);
  assert.match(row("__proto__").textContent, /literal/);
  await d.element("change-list").children[1].fire("click");
  assert.deepEqual(rows().map((el) => el.children[0].textContent), ["empty", "nil"]);
  await d.element("change-list").children[2].fire("click");
  assert.match(row("list").textContent, /\[\]/);
  await d.element("change-list").children[3].fire("click");
  assert.match(d.element("changes").textContent, /Create a replacement, then destroy/);
  assert.match(d.element("changes").textContent, /provider action is still proposed/);
  await d.element("change-list").children[4].fire("click");
  assert.match(d.element("changes").textContent, /Destroy, then create/);
  await d.element("change-list").children[5].fire("click");
  assert.equal(rows().length, 100);
  const controls = () => d.element("changes").children.at(-1);
  await controls().children[2].fire("click");
  assert.equal(rows().length, 100);
  assert.equal(rows()[0].children[0].textContent, "field100");
  await controls().children[2].fire("click");
  assert.equal(rows().length, 5);
  assert.equal(controls().children[2].disabled, true);
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}
