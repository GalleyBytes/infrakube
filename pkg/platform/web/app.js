"use strict";

(() => {
  const $ = (id) => document.getElementById(id);
  const state = {
    me: null, csrf: "", stacks: [], stack: null, run: null, runPage: null,
    stackSeq: 0, runSeq: 0, metricSeq: 0,
    fleetSeq: 0, busy: false, loading: false, metricsLoading: false,
    auditSeq: 0, moduleSeq: 0, sourceSeq: 0, route: null,
    sourceLoaded: "", contextKey: "", latestRun: "", signingOut: false, pendingDecision: null,
    planEvidence: null, changePage: 0, changeAddress: "", focusRunPicker: false, rawPlan: false, rawResource: false,
    admin: null, adminSeq: 0, adminSaving: false, adminConflict: false,
    moduleAdmin: null, moduleAdminSeq: 0, moduleAdminSaving: 0, moduleAdminConflict: false, moduleAdminAccess: false, moduleTags: [],
  };
  const node = (tag, text, className) => {
    const element = document.createElement(tag);
    if (text !== undefined && text !== null) element.textContent = String(text);
    if (className) element.className = className;
    return element;
  };
  const message = (target, text) => $(target).replaceChildren(node("p", text, "muted"));
  const pathID = (id) => encodeURIComponent(String(id));
  const params = () => new URLSearchParams(window.location.search);
  const runKind = () => params().get("kind") === "drift" ? "drift" : "plan";
  const runPageQuery = () => {
    const query = pageQuery(params(), "runOffset");
    query.set("kind", runKind());
    if (params().has("runBefore")) query.set("before", params().get("runBefore"));
    return query;
  };
  const pageNumber = (value, fallback = 0, max = Number.MAX_SAFE_INTEGER) => {
    const n = Number(value);
    return value !== null && value !== "" && Number.isSafeInteger(n) && n >= 0 ? Math.min(n, max) : fallback;
  };
  const pageQuery = (query = params(), offsetKey = "offset") => {
    const limit = Math.max(1, pageNumber(query.get("limit"), 25, 100));
    return new URLSearchParams({ limit: String(limit), offset: String(pageNumber(query.get(offsetKey))) });
  };
  function pageEnvelope(data) {
    if (!data || !Array.isArray(data.items) || !Number.isSafeInteger(data.total) || data.total < 0 ||
      !Number.isSafeInteger(data.limit) || data.limit < 1 || data.limit > 100 ||
      !Number.isSafeInteger(data.offset) || data.offset < 0 || typeof data.hasMore !== "boolean") {
      throw new Error("The platform returned an invalid paginated response.");
    }
    return data;
  }
  function link(label, href, className) {
    const anchor = node("a", label, className);
    anchor.setAttribute("href", href);
    return anchor;
  }
  function currentURL(changes = {}, pathname = window.location.pathname) {
    const query = params();
    Object.entries(changes).forEach(([key, value]) => {
      if (value === "" || value === null || value === undefined) query.delete(key);
      else query.set(key, String(value));
    });
    const suffix = query.toString();
    return pathname + (suffix ? `?${suffix}` : "");
  }
  function fleetURL() {
    const query = params();
    const fleet = new URLSearchParams();
    ["search", "team", "environment", "limit", "offset"].forEach((key) => {
      if (query.has(key)) fleet.set(key, query.get(key));
    });
    return "/" + (fleet.toString() ? `?${fleet}` : "");
  }
  function stackURL(id, changes = {}) {
    return currentURL(changes, `/stacks/${pathID(id)}`);
  }
  function pagination(target, page, key = "offset") {
    const wrapper = $(target);
    wrapper.classList.toggle("hidden", target === "run-pagination" && page.offset === 0 && !page.hasMore);
    const start = page.items.length ? page.offset + 1 : 0;
    const end = page.items.length ? page.offset + page.items.length : 0;
    wrapper.replaceChildren(node("span", `${start}-${end} of ${page.total}`, "muted"));
    [["Previous", Math.max(0, page.offset - page.limit), page.offset > 0],
      ["Next", page.offset + page.limit, page.hasMore]].forEach(([label, offset, enabled]) => {
      const control = enabled ? link(label, currentURL({ [key]: offset || null }), "button secondary") : node("button", label, "button secondary");
      if (!enabled) { control.type = "button"; control.disabled = true; }
      wrapper.append(control);
    });
  }
  const date = (value) => {
    if (!value) return "Not reported";
    const parsed = new Date(value);
    return Number.isNaN(parsed.getTime()) ? String(value) : parsed.toLocaleString();
  };
  const runDate = (value, compact = false) => {
    if (!value) return "Date not reported";
    const parsed = new Date(value);
    if (Number.isNaN(parsed.getTime())) return "Date not reported";
    return parsed.toLocaleString(undefined, {
      year: compact ? undefined : "numeric", month: "short", day: "numeric",
      hour: "numeric", minute: "2-digit", second: compact ? undefined : "2-digit",
      timeZoneName: compact ? undefined : "short",
    });
  };
  function closeRunPicker(restoreFocus = false) {
    $("run-picker-panel").classList.add("hidden");
    $("run-picker-toggle").setAttribute("aria-expanded", "false");
    if (restoreFocus) $("run-picker-toggle").focus();
  }
  function renderRunChoices(page, selected) {
    $("run-picker-heading").textContent = runKind() === "drift" ? "Drift checks" : "Plans";
    const cutoff = params().get("runBefore");
    const parsed = new Date(cutoff);
    $("run-before").value = cutoff && !Number.isNaN(parsed.getTime())
      ? new Date(parsed.getTime() - parsed.getTimezoneOffset() * 60000).toISOString().slice(0, 19) : "";
    $("clear-run-before").classList.toggle("hidden", !cutoff);
    $("run-picker-state").textContent = page.items.length ? "" : cutoff ? "No runs on or before that time." : "No runs on this page.";
    $("run-list").replaceChildren(...page.items.map((run) => {
      const item = link("", stackURL(state.stack.id, { run: run.id }), "run-choice");
      if (run.id === selected) item.setAttribute("aria-current", "true");
      const heading = node("span", undefined, "run-choice-heading");
      const timestamp = node("time", runDate(run.createdAt));
      if (run.createdAt) timestamp.setAttribute("datetime", run.createdAt);
      heading.append(timestamp, node("span", run.id === state.latestRun ? "Latest" : "Older", "run-marker"));
      item.append(heading, node("span", [
        statusLabel(run.status),
        run.planDigest ? `${run.changes?.length || 0} resource changes` : "No saved plan",
        run.generation === undefined ? "" : `Generation ${run.generation}`,
      ].filter(Boolean).join(" / "), "run-choice-context"));
      item.addEventListener("click", (event) => {
        if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
        state.focusRunPicker = true;
        closeRunPicker();
      });
      return item;
    }));
    pagination("run-pagination", page, "runOffset");
  }
  const format = (value) => value === undefined ? "Not reported" : JSON.stringify(value, null, 2);
  const ownershipLabel = (value) => value === "git" ? "Kubernetes manifest" : value === "api" ? "Platform API" : value;
  const showJSON = (target, value) => {
    const pre = node("pre", format(value), "json");
    pre.tabIndex = 0;
    target.replaceChildren(pre);
  };
  const notice = (text) => {
    $("notice").textContent = text;
    $("notice").classList.toggle("hidden", !text);
  };
  function updateSignInLink() {
    $("login").setAttribute("href", "/auth/login?prompt=login&returnTo=" + encodeURIComponent(window.location.pathname + window.location.search));
  }

  async function api(path, options = {}) {
    const method = options.method || "GET";
    const headers = { Accept: "application/json" };
    if (method !== "GET") {
      if (!state.csrf) throw new Error("Sign in again before making changes. No CSRF token is available.");
      headers["Content-Type"] = "application/json";
      headers["X-CSRF-Token"] = state.csrf;
    }
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 45000);
    try {
      const response = await fetch(path, {
        method, headers, credentials: "same-origin", redirect: "error", cache: "no-store",
        signal: controller.signal,
        ...(options.body === undefined ? {} : { body: JSON.stringify(options.body) }),
      });
      const text = await response.text();
      let data;
      try { data = text ? JSON.parse(text) : null; } catch (_) {
        throw new Error("The platform returned an invalid JSON response.");
      }
      if (!response.ok) {
        if (response.status === 401) {
          state.me = null;
          state.csrf = "";
          updateSignInLink();
          $("login").classList.remove("hidden");
          $("identity").textContent = "Session expired";
          $("logout").classList.add("hidden");
          $("nav-audit").classList.add("hidden");
          $("nav-admin").classList.add("hidden");
          $("admin-form").classList.add("hidden");
          state.admin = null;
          ++state.adminSeq;
          state.moduleAdmin = null;
          state.moduleAdminAccess = false;
          ++state.moduleAdminSeq;
          $("module-administration").classList.add("hidden");
          $("module-admin-link").classList.add("hidden");
          $("tab-evidence").classList.add("hidden");
          setConnection(false, "Sign in required");
          updateActions();
        }
        const error = new Error(data && typeof data.error === "string" ? data.error : `Request failed (${response.status}).`);
        error.status = response.status;
        throw error;
      }
      return data;
    } catch (error) {
      if (error.name === "AbortError") throw new Error("The platform request timed out. Refresh before retrying a change.");
      throw error;
    } finally {
      clearTimeout(timer);
    }
  }

  function setConnection(ok, text) {
    $("connection-dot").className = `dot ${ok ? "online" : "offline"}`;
    $("connection-text").textContent = text;
  }
  function statusKind(status) {
    const normalized = String(status || "unknown").toLowerCase();
    return /^(ready|healthy|succeeded|applied|approved|complete|completed)$/.test(normalized) ? "good"
      : /fail|error|denied|degraded/.test(normalized) ? "bad"
      : /drift|pending|review|await|blocked|stale/.test(normalized) ? "warn" : "info";
  }
  const statusLabel = (status) => status === "AwaitingApproval" ? "Awaiting approval" : status || "Unknown";
  function badge(status) {
    return node("span", statusLabel(status), `badge ${statusKind(status)}`);
  }
  function fieldGrid(target, entries) {
    const items = entries.map(([label, value, href]) => {
      const wrapper = node("div", undefined, "context-item");
      const dl = node("dl");
      const dd = node("dd");
      const text = value === undefined || value === null || value === "" ? "Not reported" : value;
      dd.append(href ? link(text, href) : node("span", text));
      dl.append(node("dt", label), dd);
      wrapper.append(dl);
      return wrapper;
    });
    $(target).replaceChildren(...items);
  }
  function disclosure(label, ...children) {
    const details = node("details", undefined, "disclosure");
    details.append(node("summary", label), ...children);
    return details;
  }
  function inputTable(inputs, valueLabel = "Value") {
    const table = node("table", undefined, "input-table");
    const head = node("tr");
    head.append(node("th", "Input"), node("th", valueLabel));
    table.append(head);
    Object.entries(inputs || {}).forEach(([key, value]) => {
      const row = node("tr");
      row.append(node("td", key), node("td", value === "" ? "(empty string)" : String(value)));
      table.append(row);
    });
    return table;
  }
  function filterOptions(id, values) {
    const select = $(`${id}-options`);
    const options = [];
    [...new Set(values.filter(Boolean))].sort().forEach((value) => options.push(new Option(value, value)));
    select.replaceChildren(...options);
  }

  async function loadFleet() {
    const seq = ++state.fleetSeq;
    $("refresh").disabled = true;
    $("fleet-state").classList.remove("hidden");
    $("fleet-state").textContent = "Loading your infrastructure...";
    try {
      const query = pageQuery();
      ["search", "team", "environment"].forEach((key) => { if (params().has(key)) query.set(key, params().get(key)); });
      const page = pageEnvelope(await api(`/api/v1/stacks?${query}`));
      if (seq !== state.fleetSeq) return;
      const stacks = page.items;
      state.stacks = stacks;
      filterOptions("team", [...(page.facets?.teams || stacks.map((s) => s.team)), params().get("team")]);
      filterOptions("environment", [...(page.facets?.environments || stacks.map((s) => s.environment)), params().get("environment")]);
      $("team").value = params().get("team") || "";
      $("environment").value = params().get("environment") || "";
      $("count-total").textContent = page.total;
      $("count-ready").textContent = stacks.filter((s) => /^(succeeded|ready|healthy)$/i.test(s.status)).length;
      $("count-attention").textContent = stacks.filter((s) => /drift|fail|error|degraded|blocked|denied|stale/i.test(s.status)).length;
      $("count-envs").textContent = new Set(stacks.map((s) => s.environment).filter(Boolean)).size;
      $("fleet-updated").textContent = `Fetched ${new Date().toLocaleTimeString()}`;
      renderFleet();
      $("inventory-count").textContent = `${page.total} matching stacks`;
      pagination("fleet-pagination", page);
    } catch (error) {
      if (seq !== state.fleetSeq) return;
      state.stacks = [];
      $("fleet-body").replaceChildren();
      $("fleet-pagination").replaceChildren();
      ["count-total", "count-ready", "count-attention", "count-envs"].forEach((id) => { $(id).textContent = "--"; });
      $("inventory-count").textContent = "";
      $("fleet-updated").textContent = "Fetch failed";
      $("fleet-state").textContent = `Unable to load stacks: ${error.message} Use Refresh fleet to retry.`;
      $("fleet-state").classList.remove("hidden");
    } finally {
      if (seq === state.fleetSeq) $("refresh").disabled = false;
    }
  }

  function renderFleet() {
    const visible = state.stacks;
    $("fleet-body").replaceChildren(...visible.map((stack) => {
      const row = node("tr");
      row.classList.toggle("selected", Boolean(state.stack && state.stack.id === stack.id));
      const name = node("td");
      const button = link(stack.name || stack.id, fleetURL().replace(/^\/(?=\?|$)/, `/stacks/${pathID(stack.id)}`), "stack-link");
      name.append(button, node("span", `${stack.module || "No module"}${stack.release ? ` @ ${stack.release}` : ""}`, "cell-secondary"));
      const region = node("td", stack.region || "--");
      region.append(node("span", stack.engine || "--", "cell-secondary"));
      const status = node("td");
      status.append(badge(stack.status));
      row.append(name, node("td", stack.team || "--"), node("td", stack.environment || "--"), region, status, node("td", date(stack.updatedAt), "muted"));
      return row;
    }));
    $("fleet-state").classList.toggle("hidden", visible.length > 0);
    $("fleet-state").textContent = params().has("search") || params().has("team") || params().has("environment")
      ? "No stacks match these filters."
      : "No stacks to display.";
  }

  function historicalRun() {
    const selected = state.run?.id || params().get("run");
    return Boolean(state.stack && selected && state.latestRun && selected !== state.latestRun);
  }
  function tabAvailable(name) {
    if (name === "evidence" && state.me?.capabilities?.audit !== true) return false;
    return !historicalRun() || name === "changes" || name === "execution";
  }
  function reviewRequestEligible(run) {
    return Boolean(run && run.status === "AwaitingApproval" &&
      run.capabilities?.requestReview !== false && run.capabilities?.approve !== true && run.requestedBy === "kubernetes-manifest" && !run.reviewRequestedBy && run.planDigest);
  }
  function approvalEligible(run) {
    if (!run || run.capabilities?.approve === false || run.status !== "AwaitingApproval" || !run.planDigest || !state.me?.subject) return false;
    if (run.capabilities?.approve === true) return true;
    const requester = run.requestedBy === "kubernetes-manifest" ? run.reviewRequestedBy : run.requestedBy;
    return Boolean(requester && requester !== state.me.subject);
  }
  function updateActions() {
    const historical = historicalRun();
    document.querySelectorAll("[data-tab]").forEach((item) => item.classList.toggle("hidden", !tabAvailable(item.dataset.tab)));
    $("source-location").classList.toggle("hidden", historical);
    $("run-kind").classList.toggle("hidden", historical);
    $("run-actions").classList.toggle("hidden", historical);
    const disabled = !state.csrf || !state.stack || state.busy || state.loading || state.signingOut || historical;
    $("create-plan").disabled = disabled || state.stack?.capabilities?.operate === false;
    $("create-drift").disabled = disabled || state.stack?.capabilities?.operate === false;
    const reasonLength = $("reason").value.trim().length;
    const noDecision = disabled || !state.run || state.run.status !== "AwaitingApproval" || !state.run.planDigest || reasonLength > 1024;
    const canRequest = reviewRequestEligible(state.run);
    $("request-review").classList.toggle("hidden", !canRequest);
    $("request-review").disabled = noDecision || !canRequest;
    $("approve").disabled = noDecision || !approvalEligible(state.run);
    $("deny").disabled = noDecision || state.run?.capabilities?.deny === false;
    $("confirm-decision").disabled = noDecision || !state.pendingDecision;
    $("cancel-decision").disabled = state.busy;
    $("logout").disabled = state.signingOut;
    $("load-metrics").disabled = !state.stack || state.loading || state.metricsLoading;
    $("run-picker-toggle").disabled = state.busy || state.loading || !state.stack;
    $("refresh-detail").disabled = state.busy || state.loading || historical;
    $("toggle-raw-plan").disabled = state.loading || !state.planEvidence?.publishedPlan;
  }

  function clearRun(text) {
    closeDecision();
    state.run = null;
    state.planEvidence = null;
    state.rawPlan = false;
    state.rawResource = false;
    $("toggle-raw-plan").checked = false;
    $("raw-plan").classList.add("hidden");
    $("raw-plan").replaceChildren();
    state.changePage = 0;
    state.changeAddress = "";
    $("change-search").value = "";
    $("include-unchanged").checked = false;
    $("change-review").classList.add("hidden");
    $("change-list").replaceChildren();
    $("change-pagination").replaceChildren();
    $("run-summary").replaceChildren(node("p", text, "run-reason"));
    $("run-summary").className = "run-summary info";
    $("changes").replaceChildren(node("p", text, "muted"));
    $("changes-count").textContent = "";
    $("plan-output").textContent = text;
    $("policy").replaceChildren(node("p", text, "muted"));
    $("decision-status").textContent = text;
    $("decision-panel").classList.add("hidden");
    $("review-status").textContent = "";
    $("run-context").replaceChildren(node("p", text, "muted"));
    $("logs").textContent = text;
    $("run-picker-toggle").textContent = runKind() === "drift" ? "Select drift check" : "Select plan";
    $("run-picker-toggle").removeAttribute("data-run-id");
    updateActions();
  }

  async function loadStack(id, focus = false, preferredRun = "") {
    const seq = ++state.stackSeq;
    ++state.runSeq;
    ++state.metricSeq;
    const sameStack = state.stack && state.stack.id === id;
    if (!sameStack) { closeRunPicker(); state.focusRunPicker = false; }
    const selected = preferredRun || params().get("run") || "";
    state.loading = true;
    state.metricsLoading = false;
    state.stack = null;
    state.runPage = null;
    state.sourceLoaded = "";
    $("source-location").textContent = "Loading manifest location...";
    $("detail").classList.remove("hidden");
    $("stack-name").textContent = "Loading stack context...";
    $("stack-meta").textContent = "";
    $("context-grid").replaceChildren();
    $("stack-details").replaceChildren();
    $("stack-inputs").replaceChildren();
    $("run-list").replaceChildren();
    $("run-picker-state").textContent = "Loading runs...";
    if (!sameStack) $("reason").value = "";
    clearRun("Loading run context...");
    message("stack-audit", "Not loaded.");
    $("stack-audit-pagination").replaceChildren();
    message("stack-source", "Source has not been requested.");
    message("metrics-result", "Not loaded.");
    updateActions();
    if (focus) {
      $("detail").scrollIntoView({ behavior: "auto", block: "start" });
      $("stack-name").focus({ preventScroll: true });
    }
    try {
      const [stack, runsResponse] = await Promise.all([
        api(`/api/v1/stacks/${pathID(id)}`),
        api(`/api/v1/stacks/${pathID(id)}/runs?${runPageQuery()}`),
      ]);
      if (seq !== state.stackSeq) return;
      const runPage = pageEnvelope(runsResponse);
      if (!stack || stack.id !== id) throw new Error("Invalid stack context response.");
      state.stack = stack;
      state.runPage = runPage;
      state.latestRun = runPage.latestRun || runPage.items[0]?.id || "";
      $("stack-name").textContent = stack.name || stack.id;
      $("page-name").textContent = stack.name || stack.id;
      document.title = `${stack.name || stack.id} | Infrakube`;
      $("stack-meta").replaceChildren(node("span", stack.team || "No team", "meta-chip"), node("span", stack.environment || "No environment", "meta-chip"));
      fieldGrid("context-grid", [
        ["Account", stack.account], ["Region", stack.region], ["Engine", stack.engine],
        ["Module", stack.module, stack.module ? `/modules/${pathID(stack.module)}` : null], ["Release", stack.release], ["Ownership", ownershipLabel(stack.ownership)],
      ]);
      fieldGrid("stack-details", [
        ["Stack ID", stack.id], ["Namespace", stack.namespace], ["Stack status", statusLabel(stack.status)],
        ["Desired generation", stack.generation], ["Observed generation", stack.observedGeneration], ["Updated", date(stack.updatedAt)],
      ]);
      $("stack-inputs").replaceChildren(Object.keys(stack.inputs || {}).length ? inputTable(stack.inputs) : node("p", "No inputs.", "muted"));
      const runID = selected || state.latestRun;
      renderRunChoices(runPage, runID);
      $("latest-run").setAttribute("href", stackURL(id, { run: null, runOffset: null, runBefore: null }));
      const older = Boolean(runID && state.latestRun && runID !== state.latestRun);
      $("latest-run").classList.toggle("hidden", !older && !params().has("runBefore"));
      $("run-selection").textContent = older ? "Historical" : runID ? "Latest" : "No runs";
      $("run-selection").classList.toggle("historical", older);
      $("detail").classList.toggle("historical", older);
      $("run-selection").setAttribute("title", runID);
      state.loading = false;
      if (!older) loadSource(id);
      activateTab();
      if (runID) {
        await loadRun(runID);
      } else {
        clearRun(`No ${runKind() === "drift" ? "drift checks" : "plans"} yet.`);
        $("run-summary").replaceChildren(node("strong", `No ${runKind() === "drift" ? "drift checks" : "plans"} yet`), node("p", runKind() === "drift" ? "Run a drift check to compare infrastructure without applying." : "Create a plan to evaluate the current manifest.", "muted"));
        $("run-summary").classList.remove("hidden");
      }
    } catch (error) {
      if (seq !== state.stackSeq) return;
      state.stack = null;
      $("stack-name").textContent = "Stack context unavailable";
      $("stack-meta").textContent = error.message;
      $("run-selection").textContent = error.status === 404 ? "This stack was not found or is outside your visible scope." : error.status === 403 ? "You are not authorized to view this stack." : "Use Refresh stack to retry.";
      $("run-pagination").replaceChildren();
      $("latest-run").classList.add("hidden");
      $("run-picker-state").textContent = `Runs unavailable: ${error.message}`;
      clearRun("Run context unavailable. Reopen this stack from the inventory to retry.");
      message("stack-audit", "Audit evidence unavailable until the stack is reloaded.");
    } finally {
      if (seq === state.stackSeq) {
        state.loading = false;
        updateActions();
        if (state.focusRunPicker) {
          state.focusRunPicker = false;
          $("run-picker-toggle").focus();
        }
      }
    }
  }

  async function loadRun(id) {
    const seq = ++state.runSeq;
    const stackSeq = state.stackSeq;
    const previousDigest = state.run?.planDigest;
    state.loading = true;
    clearRun("Loading selected run...");
    try {
      const run = await api(`/api/v1/runs/${pathID(id)}`);
      if (seq !== state.runSeq || stackSeq !== state.stackSeq) return;
      if (!run || run.stackId !== state.stack?.id) throw new Error("Run does not belong to the selected stack.");
      state.run = run;
      $("run-picker-toggle").textContent = `${run.kind === "drift" ? "Drift check" : "Plan"} / ${runDate(run.createdAt, true)}`;
      $("run-picker-toggle").setAttribute("data-run-id", id);
      $("run-picker-toggle").setAttribute("title", runDate(run.createdAt));
      if (previousDigest !== run.planDigest) $("reason").value = "";
      $("plan-heading").textContent = run.kind === "drift" ? "Drift check output (read-only)" : "Saved infrastructure plan";
      renderRunSummary(run);
      fieldGrid("run-context", [
        ["Run ID", run.id], ["Kind", run.kind], ["Status", run.status],
        ["Requested by", run.requestedBy], ["Review requester", run.reviewRequestedBy], ["Review requested", run.reviewRequestedAt ? date(run.reviewRequestedAt) : "Not requested"],
        ["Approved by", run.approvedBy], ["Job", run.jobName],
        ["Created", date(run.createdAt)], ["Updated", date(run.updatedAt)], ["Approval expires", date(run.approvalExpires)],
        ["Generation", run.generation], ["Reason", run.reason], ["Failure category", run.failureCategory],
      ]);
      renderChanges(run);
      $("decision-panel").classList.toggle("hidden", historicalRun() || run.status !== "AwaitingApproval");
      $("review-status").textContent = run.status !== "AwaitingApproval" ? `Review closed: ${statusLabel(run.status)}.` : run.capabilities?.selfApprove === true && approvalEligible(run)
      ? "Self approval is permitted within your scope. Review and confirm this exact plan."
      : run.requestedBy === "kubernetes-manifest"
      ? run.reviewRequestedBy
        ? `${run.reviewRequestedBy === state.me?.subject ? "You requested review" : "Review requested"}. A different approver is required.`
        : approvalEligible(run) ? "Review and confirm this exact plan." : "Request review before an independent approver can approve."
      : "A different approver is required.";
      $("decision-status").textContent = run.planDigest ? state.run.capabilities?.approve === false && state.run.capabilities?.deny === false && !reviewRequestEligible(run) ? "This identity cannot decide this plan." : "Comment optional. Decisions bind to this saved plan." : "No plan digest available.";
      await loadPlan(run, seq, stackSeq);
      if (seq !== state.runSeq || stackSeq !== state.stackSeq) return;
      $("logs").textContent = "Loading execution logs...";
      try {
        const logs = await api(`/api/v1/runs/${pathID(id)}/logs`);
        if (seq !== state.runSeq || stackSeq !== state.stackSeq) return;
        $("logs").textContent = Array.isArray(logs?.lines) && logs.lines.length ? logs.lines.join("\n") : "No log lines are available for this run yet.";
      } catch (error) {
        if (seq === state.runSeq && stackSeq === state.stackSeq) $("logs").textContent = `Logs unavailable: ${error.message}`;
      }
    } catch (error) {
      if (seq === state.runSeq && stackSeq === state.stackSeq) clearRun(`Run unavailable: ${error.message}`);
    } finally {
      if (seq === state.runSeq && stackSeq === state.stackSeq) {
        state.loading = false;
        updateActions();
      }
    }
  }

  function renderRunSummary(run) {
    const titles = {
      AwaitingApproval: reviewRequestEligible(run) ? "Ready for review" : run.capabilities?.selfApprove === true ? "Awaiting approval" : "Awaiting independent approval",
      Stale: "Plan needs refreshing", Blocked: "Execution blocked", Failed: "Run failed", Denied: "Plan denied",
      Succeeded: "Completed", Planning: "Planning in progress", Applying: "Apply in progress",
      Pending: "Run queued", Approved: "Plan approved",
    };
    const target = $("run-summary");
    const tone = ["AwaitingApproval", "Queued", "Pending", "Planning", "Applying"].includes(run.status) ? "info" : statusKind(run.status);
    target.className = `run-summary ${tone}`;
    const content = node("div");
    content.append(node("strong", `${run.kind === "drift" ? "Drift check (read-only)" : "Infrastructure plan"} / ${titles[run.status] || statusLabel(run.status)}`));
    content.append(node("p", `${runDate(run.createdAt)}${run.planDigest ? " / Saved plan available" : " / Plan not generated"}`, "run-reason"));
    if ((tone === "bad" || tone === "warn") && run.reason) content.append(node("p", run.reason, "run-reason"));
    const inspectLogs = /^(Blocked|Failed|Error)$/.test(run.status);
    target.replaceChildren(content);
    if (inspectLogs) target.append(link("Inspect logs", stackURL(state.stack.id, { tab: "logs" }), "button secondary"));
  }

  async function loadPlan(run, seq, stackSeq) {
    if (!run.planDigest) {
      $("plan-output").textContent = "No saved plan has been generated. Check this run's status and logs.";
      return;
    }
    $("plan-output").textContent = "Loading saved plan...";
    try {
      const plan = await api(`/api/v1/runs/${pathID(run.id)}/plan`);
      if (seq !== state.runSeq || stackSeq !== state.stackSeq) return;
      if (plan.runId !== run.id || plan.planDigest !== run.planDigest || !Array.isArray(plan.unchangedResources)) throw new Error("Saved plan evidence does not match the selected run.");
      if (plan.publishedPlan && (!plan.publishedPlan.format_version || !Array.isArray(plan.publishedPlan.resource_changes))) throw new Error("Published plan JSON is invalid.");
      const changes = run.changes || [];
      const count = (action) => changes.filter((change) => change.actions?.includes(action)).length;
      const lines = [
        run.kind === "drift" ? "DRIFT CHECK - read-only, never applies" : "SAVED INFRASTRUCTURE PLAN",
        `Created: ${date(run.createdAt)} / Generation: ${run.generation ?? "not reported"}`,
        `Plan: ${count("create")} to add, ${count("update")} to change, ${count("delete")} to destroy.`,
        `${plan.unchangedResources.length} unchanged / ${plan.resourceCount} resources evaluated.`,
      ];
      if (!changes.length) lines.push("No changes. The evaluated resources match this configuration.");
      $("plan-output").textContent = lines.join("\n");
      state.planEvidence = plan;
      $("include-unchanged").checked = changes.length === 0;
      renderResourceList();
    } catch (error) {
      if (seq === state.runSeq && stackSeq === state.stackSeq) $("plan-output").textContent = `Saved plan unavailable: ${error.message}`;
    }
  }

  function renderChanges(run) {
    const changes = Array.isArray(run.changes) ? run.changes : [];
    $("changes-count").textContent = `${changes.length} resource change${changes.length === 1 ? "" : "s"}`;
    renderResourceList();
    const findings = Array.isArray(run.policyFindings) ? run.policyFindings : [];
    if (findings.length) {
      const list = node("ul", undefined, "policy-list");
      findings.forEach((finding) => list.append(node("li", typeof finding === "string" ? finding : format(finding))));
      $("policy").replaceChildren(list);
    } else {
      message("policy", "No findings reported.");
    }
  }

  function resourceAddress(address) {
    const parts = [];
    let start = 0, brackets = 0, quoted = false, escaped = false;
    for (let i = 0; i < address.length; i++) {
      const char = address[i];
      if (escaped) { escaped = false; continue; }
      if (quoted && char === "\\") { escaped = true; continue; }
      if (char === '"') quoted = !quoted;
      if (quoted) continue;
      if (char === "[") brackets++;
      if (char === "]") brackets--;
      if (char === "." && brackets === 0) { parts.push(address.slice(start, i)); start = i + 1; }
    }
    parts.push(address.slice(start));
    let end = 0;
    while (parts[end] === "module" && parts[end + 1]) end += 2;
    return { module: parts.slice(0, end).join(".") || "Root module", resource: parts.slice(end).join(".") || address };
  }
  function resourceAction(change) {
    const actions = change.actions || [];
    if (actions.includes("create") && actions.includes("delete")) return "Replace";
    return ({ create: "Create", update: "Update", delete: "Destroy", read: "Read", "no-op": "Unchanged" })[actions[0]] || actions.join(" + ") || "Action not reported";
  }
  function renderResourceList(focusSelection = false) {
    if (!state.run) return;
    const changes = state.run.changes || [];
    const unchanged = (state.planEvidence?.unchangedResources || []).map((address) => ({ address, actions: ["no-op"] }));
    const all = $("include-unchanged").checked ? changes.concat(unchanged) : changes;
    const query = $("change-search").value.trim().toLowerCase();
    const filtered = all.filter((change) => `${change.address} ${resourceAction(change)}`.toLowerCase().includes(query));
    $("change-review").classList.toggle("hidden", state.rawPlan || !changes.length && !unchanged.length);
    state.changePage = Math.min(state.changePage, Math.max(0, Math.ceil(filtered.length / 25) - 1));
    const visible = filtered.slice(state.changePage * 25, (state.changePage + 1) * 25);
    const selected = visible.find((change) => change.address === state.changeAddress) || visible[0];
    state.changeAddress = selected?.address || "";
    let selectedButton;
    $("change-list").replaceChildren(...visible.map((change) => {
      const address = resourceAddress(change.address);
      const button = node("button", undefined, "resource-choice");
      button.type = "button";
      button.setAttribute("aria-pressed", String(change === selected));
      button.setAttribute("title", change.address);
      button.append(node("span", address.resource, "resource-name"), node("span", resourceAction(change), "badge"),
        node("code", address.module, "resource-module"));
      if (change === selected) selectedButton = button;
      button.addEventListener("click", () => { state.changeAddress = change.address; renderResourceList(true); });
      return button;
    }));
    const controls = $("change-pagination");
    controls.replaceChildren(node("span", `${filtered.length ? state.changePage * 25 + 1 : 0}-${state.changePage * 25 + visible.length} of ${filtered.length}`, "muted"));
    [["Previous resources", -1], ["Next resources", 1]].forEach(([label, step]) => {
      const button = node("button", step < 0 ? "Previous" : "Next", "button small secondary");
      button.type = "button";
      button.setAttribute("aria-label", label);
      button.disabled = step < 0 ? state.changePage === 0 : (state.changePage + 1) * 25 >= filtered.length;
      button.addEventListener("click", () => { state.changePage += step; renderResourceList(true); });
      controls.append(button);
    });
    if (selected) renderResourceDiff(selected);
    else message("changes", query ? "No matching resources." : "No resource changes reported.");
    if (focusSelection) selectedButton?.focus();
  }
  function changedFields(change) {
    const missing = undefined;
    const creating = change.actions?.length === 1 && change.actions[0] === "create";
    const destroying = change.actions?.length === 1 && change.actions[0] === "delete";
    const pending = [{ path: "", before: creating ? missing : change.before, after: destroying ? missing : change.after }];
    const rows = [];
    while (pending.length) {
      const item = pending.pop();
      if (item.before === item.after) continue;
      const object = (value) => value !== null && typeof value === "object";
      const left = object(item.before), right = object(item.after);
      if ((left || item.before === missing) && (right || item.after === missing) && (left || right) &&
        (!left || !right || Array.isArray(item.before) === Array.isArray(item.after))) {
        const keys = [...new Set([...Object.keys(item.before || {}), ...Object.keys(item.after || {})])];
        if (keys.length) {
          for (let i = keys.length - 1; i >= 0; i--) {
            const key = keys[i];
            const indexed = Array.isArray(item.before) || Array.isArray(item.after);
            const part = indexed ? `[${key}]` : /^[a-zA-Z_][a-zA-Z0-9_]*$/.test(key) ? `${item.path ? "." : ""}${key}` : `[${JSON.stringify(key)}]`;
            pending.push({ path: item.path + part,
              before: Object.hasOwn(item.before || {}, key) ? item.before[key] : missing,
              after: Object.hasOwn(item.after || {}, key) ? item.after[key] : missing });
          }
          continue;
        }
        if (left && right && Array.isArray(item.before) === Array.isArray(item.after)) continue;
      }
      rows.push(item);
    }
    return rows;
  }
  function renderResourceDiff(change) {
    const target = $("changes");
    const address = resourceAddress(change.address);
    const heading = node("div", undefined, "section-title plan-view-tools");
    const control = node("label", undefined, "view-switch");
    const toggle = node("input");
    toggle.type = "checkbox";
    toggle.setAttribute("role", "switch");
    toggle.checked = state.rawResource;
    toggle.disabled = !state.planEvidence?.publishedPlan;
    const track = node("span", undefined, "switch-track");
    track.setAttribute("aria-hidden", "true");
    control.append(toggle, track, node("span", "Raw resource"));
    toggle.addEventListener("change", () => {
      state.rawResource = toggle.checked;
      renderResourceDiff(change).focus();
    });
    heading.append(node("h3", address.resource), control);
    target.replaceChildren(heading, node("code", address.module, "selected-module"),
      node("p", resourceAction(change), "resource-action"));
    if (state.rawResource) {
      const resource = state.planEvidence?.publishedPlan?.resource_changes.find((resource) => resource.address === change.address);
      target.append(resource ? rawPlanView({ resource_changes: [resource] }, true) : node("p", "Raw resource unavailable in this saved plan.", "source-warning"));
      return toggle;
    }
    if (change.actions?.[0] === "no-op") {
      target.append(node("p", "No changes proposed at plan time.", "muted"));
      return toggle;
    }
    if (change.actions?.includes("create") && change.actions?.includes("delete")) {
      target.append(node("p", change.actions[0] === "delete" ? "Destroy, then create a replacement." : "Create a replacement, then destroy the previous resource.", "source-warning"));
    }
    const fields = changedFields(change);
    if (!fields.length) {
      target.append(node("p", "No public attribute differences in this saved preview. The provider action is still proposed.", "muted"));
      return toggle;
    }
    target.append(node("p", "- At plan time / + Proposed. Only changed, published attributes are shown.", "diff-legend"));
    const table = node("table", undefined, "attribute-diff");
    const head = node("thead"), headings = node("tr"), body = node("tbody");
    headings.append(node("th", "Attribute"), node("th", "Change"));
    head.append(headings); table.append(head, body); target.append(table);
    let page = 0;
    const controls = node("div", undefined, "change-pagination");
    target.append(controls);
    const value = (raw) => {
      const text = raw === undefined ? "(not in saved preview)" : JSON.stringify(raw);
      return text.length > 500 ? disclosure(`View value (${text.length} characters)`, node("pre", text, "json")) : node("code", text);
    };
    const renderPage = (focusLabel = "") => {
      body.replaceChildren(...fields.slice(page * 100, (page + 1) * 100).map((field) => {
        const row = node("tr"), path = node("th"), cell = node("td");
        path.setAttribute("scope", "row");
        path.append(node("code", field.path || "(resource)"));
        [["- ", field.before, "diff-removed"], ["+ ", field.after, "diff-added"]].forEach(([prefix, raw, className]) => {
          const line = node("div", undefined, className);
          line.append(node("span", prefix), value(raw)); cell.append(line);
        });
        row.append(path, cell);
        return row;
      }));
      controls.replaceChildren(node("span", `${page * 100 + 1}-${Math.min((page + 1) * 100, fields.length)} of ${fields.length} changed attributes`, "muted"));
      if (fields.length <= 100) return;
      let focusTarget, fallback;
      [["Previous attributes", -1], ["Next attributes", 1]].forEach(([label, step]) => {
        const button = node("button", label, "button small secondary");
        button.type = "button";
        button.disabled = step < 0 ? page === 0 : (page + 1) * 100 >= fields.length;
        if (!button.disabled) {
          fallback = button;
          if (label === focusLabel) focusTarget = button;
        }
        button.addEventListener("click", () => { page += step; renderPage(label); });
        controls.append(button);
      });
      if (focusLabel) (focusTarget || fallback)?.focus();
    };
    renderPage();
    return toggle;
  }

  function rawPlanView(plan, resourceOnly = false) {
    const target = node("div");
    target.append(node("p", "Redacted view formatted from saved plan JSON. Only attributes published for this run are included.", "muted"));
    const lines = [];
    for (const resource of plan.resource_changes) {
      const change = resource.change;
      const actions = change.actions || [];
      const symbol = actions.length > 1 ? actions[0] === "delete" ? "-/+" : "+/-" : ({ create: "+", update: "~", delete: "-", read: "<=", "no-op": " " })[actions[0]] || "?";
      const action = resourceAction({ actions });
      lines.push(`# ${resource.address} / ${action}`);
      if (!change.before && !change.after) {
        lines.push("  # Attribute values were not published for this resource.", "");
        continue;
      }
      const address = resourceAddress(resource.address).resource;
      const parts = address.split(".");
      const type = resource.type || parts[0];
      const name = resource.name || (parts[1] || "").split("[")[0];
      lines.push(`${symbol} ${resource.mode === "data" ? "data" : "resource"} ${JSON.stringify(type)} ${JSON.stringify(name)} {`);
      const before = change.before || {}, after = change.after || {};
      let unchanged = 0;
      const value = (raw) => raw === undefined ? "(not in published preview)" : JSON.stringify(raw, null, 2).replace(/\n/g, "\n      ");
      for (const key of new Set([...Object.keys(before), ...Object.keys(after)])) {
        const left = Object.hasOwn(before, key) ? before[key] : undefined;
        const right = Object.hasOwn(after, key) ? after[key] : undefined;
        if (actions.length === 1 && actions[0] === "create") lines.push(`  + ${key} = ${value(right)}`);
        else if (actions.length === 1 && actions[0] === "delete") lines.push(`  - ${key} = ${value(left)}`);
        else if (JSON.stringify(left) === JSON.stringify(right)) unchanged++;
        else lines.push(`  ~ ${key} = ${value(left)} -> ${value(right)}`);
      }
      if (unchanged) lines.push(`  # (${unchanged} unchanged published attributes hidden)`);
      lines.push("  # Private and unpublished attributes omitted.", "}", "");
    }
    if (!plan.resource_changes.length) lines.push("No resource changes in this saved plan.");
    const text = node("pre", lines.join("\n"), "json raw-plan-code");
    text.tabIndex = 0;
    text.setAttribute("aria-label", resourceOnly ? "Resource plan text" : "Full plan text");
    const json = node("pre", format(resourceOnly ? plan.resource_changes[0] : plan), "json raw-plan-code");
    json.tabIndex = 0;
    json.setAttribute("aria-label", resourceOnly ? "Published resource JSON" : "Published plan JSON");
    target.append(text, disclosure("JSON", json));
    return target;
  }

  function closeDecision(restoreFocus = false) {
    const pending = state.pendingDecision;
    state.pendingDecision = null;
    $("decision-confirmation").classList.add("hidden");
    $("decision-actions").classList.remove("hidden");
    if (restoreFocus && pending) $(pending.action).focus();
  }

  async function mutate(action, confirmed = false) {
    if (state.busy || state.loading || state.signingOut || !state.csrf || !state.stack || historicalRun()) return;
    const stackID = state.stack.id;
    const run = state.run;
    const reason = $("reason").value.trim();
    const reviewAction = action === "request-review";
    const decision = reviewAction || action === "approve" || action === "deny";
    if (decision && (run?.status !== "AwaitingApproval" || !run.planDigest || reason.length > 1024)) return;
    if (action === "deny" && run?.capabilities?.deny === false) return;
    if (reviewAction && !reviewRequestEligible(run)) return;
    if (action === "approve" && !approvalEligible(run)) return;
    if (decision && !confirmed) {
      state.pendingDecision = { action, stackID, runID: run.id, digest: run.planDigest, reason, runSeq: state.runSeq };
      $("confirmation-heading").textContent = reviewAction ? "Request review of this plan?" : action === "approve" ? "Approve this plan?" : "Deny this plan?";
      $("confirmation-context").textContent = [state.stack.name || stackID, state.stack.team, state.stack.environment, `Run ${run.id.slice(0, 12)}`, `${run.changes?.length || 0} resource changes`].filter(Boolean).join(" / ");
      $("confirmation-effect").textContent = reviewAction ? "You become the review requester. Independent approval is required unless an authorized self-approval rule applies."
        : action === "approve" ? "This authorizes this exact saved plan to apply if all execution checks pass." : "This rejects this saved plan. It will not be applied.";
      $("confirm-decision").textContent = reviewAction ? "Confirm review request" : action === "approve" ? "Confirm approval" : "Confirm denial";
      $("confirm-decision").className = action === "deny" ? "button danger" : "button primary";
      $("decision-actions").classList.add("hidden");
      $("decision-confirmation").classList.remove("hidden");
      updateActions();
      $("confirm-decision").focus();
      return;
    }
    if (decision) {
      const pending = state.pendingDecision;
      if (!pending || pending.action !== action || pending.stackID !== stackID || pending.runID !== run.id ||
        pending.digest !== run.planDigest || pending.reason !== reason || pending.runSeq !== state.runSeq) {
        closeDecision();
        notice("The selected plan or comment changed. Review it before confirming again.");
        updateActions();
        return;
      }
    }
    closeDecision();
    state.busy = true;
    notice("");
    updateActions();
    let nextRun = "";
    try {
      const path = decision ? `/api/v1/runs/${pathID(run.id)}/${action}` : `/api/v1/stacks/${pathID(stackID)}/runs`;
      const body = decision ? { planDigest: run.planDigest, reason } : { kind: action };
      const result = await api(path, { method: "POST", body });
      nextRun = decision ? run.id : result?.id || "";
      $("reason").value = "";
      notice(reviewAction ? `Human review requested for run ${run.id}. No approval was submitted; a different authorized approver must review the exact plan.` : decision ? `Decision recorded for run ${run.id}. The platform remains the authority for execution eligibility.` : `${action === "drift" ? "Drift detection" : "Plan"} requested. Run status will reflect actual execution.`);
    } catch (error) {
      notice(`Request not completed: ${error.message} Refresh the stack before retrying; do not assume a timed-out request failed.`);
    } finally {
      state.busy = false;
      if (state.stack?.id === stackID) {
        if (nextRun) {
          window.history.replaceState(null, "", stackURL(stackID, { run: nextRun, ...(!decision ? { kind: action, runOffset: null, runBefore: null } : {}) }));
          stackLinks(stackID);
        }
        await loadStack(stackID, false, nextRun);
      }
      updateActions();
    }
  }

  function renderAudit(target, entries) {
    if (!Array.isArray(entries)) throw new Error("Audit response was not a list.");
    if (!entries.length) {
      target.replaceChildren(node("p", "No audit events are visible in this scope.", "muted"));
      return;
    }
    target.replaceChildren(...entries.slice().sort((a, b) => b.sequence - a.sequence).map((entry) => {
      const row = node("article", undefined, "audit-entry");
      const time = node("div", `#${entry.sequence} / ${date(entry.time)}`, "audit-time");
      const content = node("div");
      const label = String(entry.action || "Event").replace(/[._-]+/g, " ").replace(/\b[a-z]/g, (c) => c.toUpperCase());
      content.append(node("h3", label), node("p", `Actor: ${entry.actor || "Not reported"}`));
      if (entry.stackId) content.append(link(`Stack ${entry.stackId}`, `/stacks/${pathID(entry.stackId)}${entry.runId ? `?run=${pathID(entry.runId)}` : ""}`));
      if (entry.runId) content.append(node("p", `Run: ${entry.runId}`));
      let detail = entry.detail;
      if (typeof detail === "string") {
        try { detail = JSON.parse(detail); } catch (_) { /* Plain audit messages remain plain text. */ }
      }
      if (typeof detail === "string") content.append(node("p", detail));
      else if (detail && typeof detail === "object") {
        const summary = ["reason", "status", "kind"].filter((key) => typeof detail[key] === "string").map((key) => `${key}: ${detail[key]}`).join(" / ");
        if (summary) content.append(node("p", summary));
      }
      const details = node("details");
      const json = node("div");
      showJSON(json, { ...entry, detail });
      details.append(node("summary", "Inspect event JSON"), json);
      content.append(details);
      row.append(time, content);
      return row;
    }));
  }

  async function loadStackAudit(id, seq) {
    if (state.me?.capabilities?.audit !== true) {
      message("stack-audit", "Admin audit access is required. Execution logs are available in Execution & logs.");
      return;
    }
    const auditSeq = ++state.auditSeq;
    message("stack-audit", "Loading admin-scoped evidence...");
    try {
      const query = pageQuery(params(), "auditOffset");
      query.set("stack", id);
      const page = pageEnvelope(await api(`/api/v1/audit?${query}`));
      if (seq === state.stackSeq && auditSeq === state.auditSeq) {
        renderAudit($("stack-audit"), page.items);
        pagination("stack-audit-pagination", page, "auditOffset");
      }
    } catch (error) {
      if (seq === state.stackSeq && auditSeq === state.auditSeq) message("stack-audit", error.status === 403 ? "Admin audit access is not granted for this stack. You can still inspect its execution logs." : `Audit evidence unavailable: ${error.message}`);
    }
  }
  async function loadAudit() {
    $("audit-pagination").replaceChildren();
    if (state.me?.capabilities?.audit !== true) {
      message("audit-list", "Admin audit access is required. The server has not granted this session audit capability.");
      return;
    }
    const seq = ++state.auditSeq;
    message("audit-list", "Loading audit evidence...");
    $("refresh-audit").disabled = true;
    const query = pageQuery();
    ["action", "actor", "search", "stack"].forEach((key) => { if (params().has(key)) query.set(key, params().get(key)); });
    try {
      const page = pageEnvelope(await api(`/api/v1/audit?${query}`));
      if (seq !== state.auditSeq) return;
      renderAudit($("audit-list"), page.items);
      pagination("audit-pagination", page);
    } catch (error) {
      if (seq === state.auditSeq) message("audit-list", error.status === 403 ? "Admin access denied for this audit scope. Contact your platform administrator." : `Unable to load audit evidence: ${error.message}`);
    } finally { if (seq === state.auditSeq) $("refresh-audit").disabled = false; }
  }

  const adminAllowed = () => state.me?.capabilities?.adminSettings === true;
  const listValues = (value) => [...new Set(value.split(",").map((item) => item.trim()).filter(Boolean))];
  function adminInput(row, label, value, onInput, { list, required = false, disabled = false } = {}) {
    const wrapper = node("label", label);
    const input = node("input");
    input.value = value;
    input.required = required;
    input.disabled = disabled;
    input.autocomplete = "off";
    if (list) input.setAttribute("list", list);
    input.addEventListener("input", () => onInput(input.value));
    wrapper.append(input);
    row.append(wrapper);
    return input;
  }
  function adminRemove(row, items, item, render, disabled = false) {
    const button = node("button", "Remove", "button secondary small");
    button.type = "button";
    button.disabled = disabled;
    button.addEventListener("click", () => {
      if (disabled || state.adminSaving || state.adminConflict || !adminAllowed()) return;
      items.splice(items.indexOf(item), 1);
      render();
    });
    row.append(button);
  }
  function renderAdminRows(kind) {
    const binding = kind === "bindings";
    const items = state.admin[kind];
    const target = binding ? "admin-bindings" : "admin-approval-rules";
    $(target).replaceChildren(...items.map((item) => {
      const row = node("div", undefined, "admin-row");
      const protectedBinding = binding && state.admin.bootstrapAdminGroups?.includes(item.group);
      if (protectedBinding) row.append(node("p", "Protected bootstrap binding / cannot be changed or removed", "muted protected-binding"));
      adminInput(row, binding ? "Group" : "Rule name", item[binding ? "group" : "name"], (value) => { item[binding ? "group" : "name"] = value; }, { required: true, disabled: protectedBinding });
      if (binding) {
        const label = node("label", "Role");
        const select = node("select");
        select.setAttribute("aria-label", "Role");
        ["viewer", "operator", "approver", "admin"].forEach((role) => select.append(new Option(role, role)));
        select.value = item.role;
        select.disabled = protectedBinding;
        select.addEventListener("change", () => { item.role = select.value; });
        label.append(select);
        row.append(label);
      } else {
        adminInput(row, "Groups", (item.groups || []).join(", "), (value) => { item.groups = listValues(value); }, { required: true });
      }
      ["teams", "namespaces", "environments", "modules"].forEach((key) => {
        adminInput(row, key[0].toUpperCase() + key.slice(1), (item[key] || []).join(", "), (value) => { item[key] = listValues(value); },
          { list: `admin-${key === "namespaces" ? "namespace" : key.slice(0, -1)}-options`, disabled: protectedBinding,
            required: !binding });
      });
      adminRemove(row, items, item, () => renderAdminRows(kind), protectedBinding);
      return row;
    }));
    if (!items.length) message(target, binding ? "No group bindings." : "No self-approval rules. Independent approval is required except for scoped admins.");
  }
  function renderAdminTags() {
    $("admin-required-tags").replaceChildren(...state.adminTags.map((tag) => {
      const row = node("div", undefined, "admin-row");
      adminInput(row, "Tag key", tag.key, (value) => { tag.key = value; }, { required: true });
      adminInput(row, "Required value", tag.value, (value) => { tag.value = value; });
      adminRemove(row, state.adminTags, tag, renderAdminTags);
      return row;
    }));
    if (!state.adminTags.length) message("admin-required-tags", "No required tags.");
  }
  function renderAdmin() {
    const settings = state.admin;
    renderAdminRows("bindings");
    renderAdminRows("approvalRules");
    state.adminTags = Object.entries(settings.planPolicy.requiredTags || {}).map(([key, value]) => ({ key, value }));
    renderAdminTags();
    const policy = settings.planPolicy;
    $("policy-engines").value = (policy.allowedEngines || []).join(", ");
    $("policy-modules").value = (policy.allowedModules || []).join(", ");
    $("policy-max-changes").value = policy.maxChanges;
    $("policy-deletes").checked = policy.allowDeletes;
    $("policy-replacements").checked = policy.allowReplacements;
    const suggestions = {
      module: settings.modules.map((item) => item.name), environment: settings.environments,
      team: settings.tenants.map((item) => item.team), namespace: settings.tenants.map((item) => item.namespace),
      engine: settings.modules.flatMap((item) => item.engines || []),
    };
    Object.entries(suggestions).forEach(([kind, values]) => {
      $(`admin-${kind}-options`).replaceChildren(...[...new Set(values)].sort().map((value) => new Option(value, value)));
    });
    $("admin-revision").textContent = `Revision ${settings.revision}${settings.updatedBy ? ` / ${settings.updatedBy}` : ""}${settings.updatedAt ? ` / ${date(settings.updatedAt)}` : ""}`;
    $("admin-status").textContent = settings.externalPolicyEnabled ? "External policy is also enforced. Saving these safeguards does not override it." : "Settings loaded.";
    $("admin-form").classList.remove("hidden");
  }
  async function loadAdmin() {
    if (state.adminSaving) return;
    const seq = ++state.adminSeq;
    state.admin = null;
    $("admin-form").classList.add("hidden");
    $("reload-admin").classList.toggle("hidden", !adminAllowed());
    if (!adminAllowed()) {
      $("admin-status").textContent = "Administration access is required. No settings have been requested.";
      return;
    }
    $("reload-admin").disabled = true;
    $("admin-status").textContent = "Loading settings...";
    try {
      const settings = await api("/api/v1/admin/settings");
      if (seq !== state.adminSeq || !adminAllowed()) return;
      state.admin = settings;
      state.adminConflict = false;
      $("admin-fields").disabled = false;
      renderAdmin();
    } catch (error) {
      if (seq === state.adminSeq) $("admin-status").textContent = `Unable to load settings: ${error.message}`;
    } finally { if (seq === state.adminSeq) $("reload-admin").disabled = false; }
  }
  async function saveAdmin(event) {
    event.preventDefault();
    if (!adminAllowed() || !state.admin || state.adminSaving || state.adminConflict || state.signingOut) return;
    const tags = {};
    for (const tag of state.adminTags) {
      if (!tag.key.trim() || Object.hasOwn(tags, tag.key.trim())) {
        $("admin-status").textContent = "Required tags need unique, nonempty keys.";
        return;
      }
      Object.defineProperty(tags, tag.key.trim(), { value: tag.value, enumerable: true });
    }
    const { revision, bindings, approvalRules } = state.admin;
    const planPolicy = {
      allowedEngines: listValues($("policy-engines").value), allowedModules: listValues($("policy-modules").value),
      allowDeletes: $("policy-deletes").checked, allowReplacements: $("policy-replacements").checked,
      maxChanges: Number($("policy-max-changes").value), requiredTags: tags,
    };
    const seq = state.adminSeq;
    state.adminSaving = true;
    $("admin-fields").disabled = true;
    $("reload-admin").disabled = true;
    $("admin-status").textContent = "Saving settings...";
    try {
      const settings = await api("/api/v1/admin/settings", { method: "PUT", body: { revision, bindings, approvalRules, planPolicy } });
      if (seq !== state.adminSeq || !adminAllowed()) return;
      state.admin = settings;
      renderAdmin();
      $("admin-status").textContent = "Settings saved. Future decisions use the updated policy.";
    } catch (error) {
      if (seq !== state.adminSeq) return;
      state.adminConflict = error.status === 409;
      $("admin-status").textContent = state.adminConflict
        ? "Settings changed in another session. Your edits have not been saved. Reload settings explicitly before editing and saving again."
        : `Settings not saved: ${error.message}`;
    } finally {
      state.adminSaving = false;
      $("admin-fields").disabled = state.adminConflict || !adminAllowed();
      $("reload-admin").disabled = false;
    }
  }
  const moduleAdminAllowed = () => !!state.me && state.route?.name === "module" &&
    state.moduleAdmin?.module === state.route.id && state.moduleAdmin?.capabilities?.configurePolicy === true;
  const moduleEditable = () => moduleAdminAllowed() && !state.moduleAdminSaving && !state.moduleAdminConflict && !state.signingOut;
  function modulePolicyFields() {
    const custom = $("module-custom-policy").checked;
    $("module-policy-fields").classList.toggle("hidden", !custom);
    $("module-policy-fields").disabled = !custom;
  }
  function renderModuleTags() {
    $("module-required-tags").replaceChildren(...state.moduleTags.map((tag) => {
      const row = node("div", undefined, "admin-row");
      adminInput(row, "Tag key", tag.key, (value) => { tag.key = value; }, { required: true });
      adminInput(row, "Required value", tag.value, (value) => { tag.value = value; });
      const remove = node("button", "Remove", "button secondary small");
      remove.type = "button";
      remove.addEventListener("click", () => {
        if (!moduleEditable()) return;
        state.moduleTags.splice(state.moduleTags.indexOf(tag), 1);
        renderModuleTags();
      });
      row.append(remove);
      return row;
    }));
    if (!state.moduleTags.length) message("module-required-tags", "No additional required tags.");
  }
  function renderModuleAdmin() {
    const settings = state.moduleAdmin;
    const global = settings.globalPolicy;
    const policy = settings.planPolicy || { ...global,
      allowedEngines: settings.engines.filter((engine) => global.allowedEngines.includes(engine)), requiredTags: {} };
    fieldGrid("module-global-policy", [
      ["Engines", global.allowedEngines.join(", ")], ["Modules", global.allowedModules.join(", ")],
      ["Maximum changes", global.maxChanges], ["Deletes", global.allowDeletes ? "Allowed" : "Denied"],
      ["Replacements", global.allowReplacements ? "Allowed" : "Denied"],
      ["Required tags", Object.entries(global.requiredTags || {}).map(([key, value]) => value ? `${key}=${value}` : key).join(", ") || "None"],
      ["External policy", settings.externalPolicyEnabled ? "Also enforced" : "Not configured"],
    ]);
    $("module-custom-policy").checked = !!settings.planPolicy;
    $("module-policy-engines").value = policy.allowedEngines.join(", ");
    $("module-policy-max-changes").value = policy.maxChanges;
    $("module-policy-deletes").checked = policy.allowDeletes;
    $("module-policy-replacements").checked = policy.allowReplacements;
    state.moduleTags = Object.entries(policy.requiredTags || {}).map(([key, value]) => ({ key, value }));
    renderModuleTags();
    modulePolicyFields();
    $("module-owner-groups").value = (settings.ownerGroups || []).join(", ");
    $("module-editor-groups").value = (settings.editorGroups || []).join(", ");
    $("module-owner-groups").disabled = !settings.capabilities.managePermissions;
    $("module-editor-groups").disabled = !settings.capabilities.managePermissions;
    $("module-permissions-note").textContent = settings.capabilities.managePermissions ? "" : "Only module owners or platform administrators can change these groups.";
    $("module-admin-revision").textContent = `Revision ${settings.revision} / ${settings.updatedBy} / ${date(settings.updatedAt)}`;
    $("module-admin-form").classList.toggle("hidden", !moduleAdminAllowed());
  }
  async function loadModuleAdmin(name = state.route?.id) {
    if (!state.me || !state.moduleAdminAccess || state.moduleAdminSaving || state.route?.name !== "module" || state.route.id !== name) return;
    const seq = ++state.moduleAdminSeq;
    state.moduleAdmin = null;
    $("module-admin-form").classList.add("hidden");
    $("reload-module-admin").disabled = true;
    $("module-admin-status").textContent = "Loading module settings...";
    try {
      const settings = await api(`/api/v1/modules/${pathID(name)}/settings`);
      if (seq !== state.moduleAdminSeq) return;
      if (settings?.module !== name || !settings.capabilities?.configurePolicy) throw new Error("Module policy permission was not granted.");
      state.moduleAdmin = settings;
      state.moduleAdminConflict = false;
      $("module-admin-fields").disabled = false;
      renderModuleAdmin();
      $("module-admin-status").textContent = settings.planPolicy ? "Additional module safeguards enabled." : "Inheriting global safeguards.";
    } catch (error) {
      if (seq === state.moduleAdminSeq) $("module-admin-status").textContent = `Module settings unavailable: ${error.message}`;
    } finally { if (seq === state.moduleAdminSeq) $("reload-module-admin").disabled = false; }
  }
  async function saveModuleAdmin(event) {
    event.preventDefault();
    if (!moduleEditable()) return;
    const tags = {};
    for (const tag of $("module-custom-policy").checked ? state.moduleTags : []) {
      if (!tag.key.trim() || Object.hasOwn(tags, tag.key.trim())) {
        $("module-admin-status").textContent = "Required tags need unique, nonempty keys.";
        return;
      }
      Object.defineProperty(tags, tag.key.trim(), { value: tag.value, enumerable: true });
    }
    const settings = state.moduleAdmin, seq = state.moduleAdminSeq;
    const permissions = settings.capabilities.managePermissions;
    const body = { revision: settings.revision, globalRevision: settings.globalRevision,
      ownerGroups: permissions ? listValues($("module-owner-groups").value) : settings.ownerGroups,
      editorGroups: permissions ? listValues($("module-editor-groups").value) : settings.editorGroups,
      planPolicy: $("module-custom-policy").checked ? {
        allowedEngines: listValues($("module-policy-engines").value), allowedModules: [settings.module],
        maxChanges: Number($("module-policy-max-changes").value), requiredTags: tags,
        allowDeletes: $("module-policy-deletes").checked, allowReplacements: $("module-policy-replacements").checked,
      } : null,
    };
    state.moduleAdminSaving = seq;
    $("module-admin-fields").disabled = true;
    $("reload-module-admin").disabled = true;
    $("module-admin-status").textContent = "Saving module settings...";
    try {
      const updated = await api(`/api/v1/modules/${pathID(settings.module)}/settings`, { method: "PUT", body });
      if (seq !== state.moduleAdminSeq) return;
      state.moduleAdmin = updated;
      renderModuleAdmin();
      $("module-admin-status").textContent = "Module settings saved.";
      if (!moduleAdminAllowed()) {
        state.moduleAdminAccess = false;
        $("module-admin-link").classList.add("hidden");
        $("module-admin-status").textContent = "Module settings saved. Your module administration access has been removed.";
      }
    } catch (error) {
      if (seq !== state.moduleAdminSeq) return;
      state.moduleAdminConflict = error.status === 409 || error.status === 403;
      $("module-admin-status").textContent = state.moduleAdminConflict
        ? "Policy or permissions changed. Your edits were not saved. Reload settings explicitly before trying again."
        : `Module settings not saved: ${error.message}`;
    } finally {
      if (seq === state.moduleAdminSeq) {
        state.moduleAdminSaving = 0;
        $("module-admin-fields").disabled = state.moduleAdminConflict || !moduleAdminAllowed();
        $("reload-module-admin").disabled = false;
      }
    }
  }
  async function loadModules() {
    const seq = ++state.moduleSeq;
    message("module-list", "Loading module catalog...");
    $("refresh-modules").disabled = true;
    try {
      const modules = await api("/api/v1/modules");
      if (seq !== state.moduleSeq) return;
      if (!Array.isArray(modules)) throw new Error("Module response was not a list.");
      $("module-list").replaceChildren(...modules.map((module) => {
        const card = node("article", undefined, "module-card");
        const title = node("h2");
        title.append(link(module.name || "Unnamed module", `/modules/${pathID(module.name)}`));
        card.append(node("span", module.release || "Unversioned", "badge"),
          title, node("p", module.description || "No description published."),
          node("p", `Engines: ${(module.engines || []).join(", ") || "Not reported"}`));
        card.append(node("p", module.source?.location || "Source location not published."), link("Inspect module and source", `/modules/${pathID(module.name)}`, "button secondary"));
        const details = node("details");
        const inputs = node("div");
        showJSON(inputs, module.inputs || {});
        details.append(node("summary", "Declared module inputs"), inputs);
        card.append(details);
        return card;
      }));
      if (!modules.length) message("module-list", "No modules have been published to your catalog.");
    } catch (error) { if (seq === state.moduleSeq) message("module-list", `Unable to load modules: ${error.message}`); }
    finally { if (seq === state.moduleSeq) $("refresh-modules").disabled = false; }
  }

  function publishedLocation(location) {
    const item = node("article", undefined, "published-location");
    item.append(node("h3", location.label || location.kind || "Published source"));
    if (location.location) item.append(node("code", location.location));
    if (location.revision) item.append(node("p", `Revision: ${location.revision}`, "muted"));
    if (location.description) item.append(node("p", location.description, "muted"));
    const anchor = publishedURL(location.url, "Open published source", "button secondary");
    if (anchor) item.append(anchor);
    return item;
  }
  function publishedURL(raw, label, className) {
    if (typeof raw !== "string") return null;
    try {
      const url = new URL(raw);
      if (url.protocol === "https:" && !url.username && !url.password) {
        const anchor = link(label, url.href, className);
        anchor.setAttribute("target", "_blank");
        anchor.setAttribute("rel", "noopener noreferrer");
        return anchor;
      }
    } catch (_) { /* Invalid published URLs remain noninteractive. */ }
    return null;
  }
  function codeBlock(content, language, label) {
    const wrapper = node("section", undefined, "source-block");
    const heading = node("div", undefined, "section-title");
    const copy = node("button", "Copy", "button secondary small");
    copy.type = "button";
    copy.setAttribute("aria-label", `Copy ${label || language || "source"}`);
    const status = node("span", "", "muted");
    status.setAttribute("role", "status");
    copy.addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(content);
        status.textContent = "Copied.";
      } catch (_) {
        status.textContent = "Select the source below to copy it.";
      }
    });
    const actions = node("div", undefined, "action-row");
    actions.append(copy, status);
    heading.append(node("h3", label || language || "Source"), actions);
    wrapper.append(heading);
    const pre = node("pre", content, "json source-code");
    pre.tabIndex = 0;
    wrapper.append(pre);
    return wrapper;
  }
  async function loadSource(id) {
    if (state.sourceLoaded === id) return;
    state.sourceLoaded = id;
    const seq = ++state.sourceSeq;
    message("stack-source", "Loading actual desired manifest and published source...");
    try {
      const source = await api(`/api/v1/stacks/${pathID(id)}/source`);
      if (seq !== state.sourceSeq || state.route?.id !== id) return;
      if (!source || typeof source.manifest?.content !== "string") throw new Error("The platform did not supply a desired manifest.");
      const target = $("stack-source");
      const manifestLocation = source.locations?.find((location) => location.kind === "git-manifest") ||
        source.locations?.find((location) => location.kind === "kubernetes") || source.locations?.[0];
      const header = $("source-location");
      header.replaceChildren(link("Open manifest", stackURL(id, { tab: "source" }), "button small secondary"));
      if (source.repository?.url && source.repository.kind !== "project-repository") {
        const repository = publishedURL(source.repository.url, source.repository.label || "Repository", "button small secondary");
        if (repository) header.append(repository);
      }
      if (manifestLocation?.url && manifestLocation.kind === "git-manifest") {
        const edit = publishedURL(manifestLocation.url, "Manifest in Git", "button small secondary");
        if (edit) header.append(edit);
      }
      if (manifestLocation) header.append(node("code", manifestLocation.location));
      target.replaceChildren(codeBlock(source.manifest.content, source.manifest.language, "Desired configuration"),
        node("p", `Ownership: ${ownershipLabel(source.ownership) || "Not published"}`, "muted"));
      if (manifestLocation) target.append(node("code", manifestLocation.location, "selected-module"));
      if (source.module?.name) target.append(link(`Module: ${source.module.name} / ${source.module.release || "release not reported"}`, `/modules/${pathID(source.module.name)}`, "button secondary"));
      const references = [
        ...(source.repository && source.repository.kind !== "project-repository" ? [source.repository] : []),
        ...(source.locations || []),
      ];
      if (references.length) target.append(disclosure("Source references", ...references.map(publishedLocation)));
    } catch (error) {
      if (seq === state.sourceSeq && state.route?.id === id) {
        message("stack-source", `Source unavailable: ${error.message} Refresh this page to retry.`);
        $("source-location").textContent = `Manifest source unavailable: ${error.message}`;
      }
    }
  }
  async function loadModule(name) {
    const seq = ++state.moduleSeq;
    $("module-admin-link").classList.add("hidden");
    $("module-administration").classList.add("hidden");
    message("module-detail", "Loading published module files...");
    try {
      const module = await api(`/api/v1/modules/${pathID(name)}`);
      if (seq !== state.moduleSeq) return;
      if (!module || module.name !== name || !Array.isArray(module.files)) throw new Error("Invalid module detail response.");
      const target = $("module-detail");
      target.replaceChildren(node("div", module.release || "Release not published", "eyebrow"),
        node("h1", module.name), node("p", module.description || "No description published.", "subtitle"),
        node("p", `Engines: ${(module.engines || []).join(", ") || "Not reported"}`, "muted"));
      if (module.source) target.append(publishedLocation(module.source));
      target.append(node("h2", "Source"));
      if (!module.files.length) target.append(node("p", "No source preview published.", "muted"));
      module.files.forEach((file) => {
        const block = codeBlock(file.content, file.language, `${file.name} / ${file.language || "text"}`);
        if (file.digest) block.append(disclosure("File digest", node("p", file.digest, "digest")));
        target.append(block);
      });
      if (module.documentation) target.append(disclosure("Documentation", node("p", module.documentation, "documentation")));
      target.append(disclosure("Input defaults", Object.keys(module.inputs || {}).length ? inputTable(module.inputs, "Default") : node("p", "No input defaults published.", "muted")));
      if (module.sourceDigest) target.append(disclosure("Published source digest", node("p", module.sourceDigest, "digest")));
      if (module.capabilities?.configurePolicy && state.me) {
        state.moduleAdminAccess = true;
        $("module-admin-link").classList.remove("hidden");
        $("module-administration").classList.remove("hidden");
        await loadModuleAdmin(name);
      }
    } catch (error) {
      if (seq === state.moduleSeq) message("module-detail", `${error.status === 404 ? "Module not found" : "Module unavailable"}: ${error.message}`);
    }
  }
  async function loadMetrics() {
    if (!state.stack || state.metricsLoading) return;
    const id = state.stack.id;
    const seq = ++state.metricSeq;
    state.metricsLoading = true;
    updateActions();
    message("metrics-result", "Loading metrics and source freshness...");
    try {
      const result = await api(`/api/v1/stacks/${pathID(id)}/metrics`);
      if (seq !== state.metricSeq || state.stack?.id !== id) return;
      const intro = node("p", "Integration response, including source, availability, and freshness where supplied:", "muted");
      const output = node("div");
      showJSON(output, result);
      $("metrics-result").replaceChildren(intro, output);
    } catch (error) {
      if (seq === state.metricSeq && state.stack?.id === id) message("metrics-result", `Metrics unavailable: ${error.message}`);
    } finally {
      if (seq === state.metricSeq) {
        state.metricsLoading = false;
        updateActions();
      }
    }
  }

  function tab(name, focus = false) {
    const runView = name === "changes" || name === "execution";
    $("run-workspace").classList.toggle("hidden", !runView);
    if (!runView) closeRunPicker();
    document.querySelectorAll("[data-tab]").forEach((button) => {
      const selected = button.dataset.tab === name;
      button.setAttribute("aria-selected", String(selected));
      button.tabIndex = selected ? 0 : -1;
      $(`pane-${button.dataset.tab}`).classList.toggle("hidden", !selected);
      if (selected && focus) button.focus();
    });
  }
  function activeTabName() {
    let name = params().get("tab") || "changes";
    name = ({ logs: "execution", audit: "evidence" })[name] || name;
    return ["context", "source", "changes", "execution", "insights", "evidence"].includes(name) && tabAvailable(name) ? name : "changes";
  }
  function activateTab() {
    const name = activeTabName();
    if (historicalRun() && !["changes", "logs", "execution"].includes(params().get("tab") || "changes")) {
      window.history.replaceState(null, "", currentURL({ tab: "changes" }));
    }
    tab(name);
    if (name === "source") loadSource(state.route.id);
    if (name === "evidence") loadStackAudit(state.route.id, state.stackSeq);
  }
  function routeInfo(pathname) {
    const simple = { "/": "fleet", "/modules": "modules", "/admin": "admin", "/audit": "audit" };
    if (simple[pathname]) return { name: simple[pathname] };
    const match = /^\/(stacks|modules)\/([^/]+)$/.exec(pathname);
    if (match) {
      try { return { name: match[1] === "stacks" ? "stack" : "module", id: decodeURIComponent(match[2]) }; }
      catch (_) { /* Invalid percent encodings are not valid resource routes. */ }
    }
    return { name: "not-found" };
  }
  async function route() {
    closeDecision();
    clearTimeout(searchTimer);
    const info = routeInfo(window.location.pathname);
    const contextKey = JSON.stringify([info.id, params().get("run"), runKind(), params().get("runOffset"), params().get("runBefore"), params().get("limit")]);
    if (info.name === "stack" && state.stack?.id === info.id && !state.loading && state.contextKey === contextKey) {
      state.route = info;
      stackLinks(info.id);
      activateTab();
      return;
    }
    ++state.stackSeq; ++state.runSeq; ++state.fleetSeq;
    ++state.metricSeq; ++state.auditSeq; ++state.moduleSeq; ++state.sourceSeq;
    ++state.moduleAdminSeq;
    state.moduleAdmin = null;
    state.moduleAdminSaving = 0;
    state.moduleAdminAccess = false;
    state.route = info;
    state.contextKey = contextKey;
    if (!state.me) updateSignInLink();
    state.loading = false;
    if (info.name !== "stack") { state.stack = null; state.run = null; state.focusRunPicker = false; closeRunPicker(); }
    const names = ["fleet", "modules", "module", "admin", "audit", "not-found"];
    names.forEach((name) => $(`${name}-view`).classList.toggle("hidden", info.name !== name));
    $("detail").classList.toggle("hidden", info.name !== "stack");
    ["fleet", "modules", "admin", "audit"].forEach((name) => {
      const active = info.name === name || (name === "fleet" && info.name === "stack") || (name === "modules" && info.name === "module");
      $(`nav-${name}`).classList.toggle("active", active);
      if (active) $(`nav-${name}`).setAttribute("aria-current", "page");
      else $(`nav-${name}`).removeAttribute("aria-current");
    });
    const title = { fleet: "Infrastructure fleet", stack: "Stack workspace", modules: "Module catalog", module: "Module source", admin: "Administration", audit: "Audit log", "not-found": "Not found" }[info.name];
    $("page-name").textContent = title;
    document.title = `${title} | Infrakube`;
    updateActions();
    if (info.name === "fleet") {
      $("nav-fleet").setAttribute("href", fleetURL());
      ["search", "team", "environment"].forEach((id) => { $(id).value = params().get(id) || ""; });
      $("page-size").value = String(Math.max(1, pageNumber(params().get("limit"), 25, 100)));
      return loadFleet();
    }
    if (info.name === "stack") {
      $("return-fleet").setAttribute("href", fleetURL());
      $("nav-fleet").setAttribute("href", fleetURL());
      stackLinks(info.id);
      tab(activeTabName());
      return loadStack(info.id);
    }
    if (info.name === "modules") return loadModules();
    if (info.name === "admin") return loadAdmin();
    if (info.name === "module") return loadModule(info.id);
    if (info.name === "audit") {
      ["action", "actor", "search"].forEach((key) => { $(`audit-${key}`).value = params().get(key) || ""; });
      return loadAudit();
    }
  }
  function stackLinks(id) {
    if (state.stack?.id === id && state.runPage && !state.loading) {
      renderRunChoices(state.runPage, params().get("run") || state.latestRun);
    }
    $("latest-run").setAttribute("href", stackURL(id, { run: null, runOffset: null, runBefore: null }));
    $("tab-changes").textContent = runKind() === "drift" ? "Drift" : "Plan";
    document.querySelectorAll("[data-tab]").forEach((anchor) => {
      const name = ({ execution: "logs", evidence: "audit" })[anchor.dataset.tab] || anchor.dataset.tab;
      anchor.setAttribute("href", stackURL(id, { tab: name, auditOffset: null }));
    });
    ["plan", "drift"].forEach((kind) => {
      $(`kind-${kind}`).setAttribute("href", stackURL(id, { kind, run: null, runOffset: null, runBefore: null }));
      $(`kind-${kind}`).classList.toggle("active", runKind() === kind);
      if (runKind() === kind) $(`kind-${kind}`).setAttribute("aria-current", "true");
      else $(`kind-${kind}`).removeAttribute("aria-current");
    });
  }

  async function signOut() {
    if (state.signingOut || !state.csrf) return;
    state.signingOut = true;
    updateActions();
    try {
      const response = await fetch("/auth/logout", {
        method: "POST", headers: { "X-CSRF-Token": state.csrf }, credentials: "same-origin", redirect: "error", cache: "no-store",
        signal: AbortSignal.timeout(15000),
      });
      if (!response.ok && response.status !== 401) throw new Error(`Sign-out failed (${response.status}). Refresh before retrying.`);
      window.location.assign("/?signedOut=1");
    } catch (error) {
      notice(`Unable to sign out: ${error.message}`);
      state.signingOut = false;
      updateActions();
    }
  }
  function navigate(href, replace = false) {
    window.history[replace ? "replaceState" : "pushState"](null, "", href);
    const loading = route();
    if (!replace) window.scrollTo(0, 0);
    return loading;
  }
  document.addEventListener("click", (event) => {
    if (event.target !== $("run-picker-toggle") && !event.target.closest(".run-picker")) closeRunPicker();
    if (event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    const anchor = event.target.closest("a[href]");
    if (!anchor || anchor.hasAttribute("download") || anchor.target || anchor.getAttribute("href").startsWith("#")) return;
    const url = new URL(anchor.href, window.location.href);
    if (url.origin !== window.location.origin || routeInfo(url.pathname).name === "not-found") return;
    event.preventDefault();
    navigate(url.pathname + url.search);
  });
  window.addEventListener("popstate", route);
  let searchTimer;
  const filterFleet = () => navigate(currentURL({
    search: $("search").value, team: $("team").value, environment: $("environment").value,
    limit: $("page-size").value, offset: null,
  }), true);
  $("search").addEventListener("input", () => {
    clearTimeout(searchTimer);
    searchTimer = setTimeout(filterFleet, 250);
  });
  ["team", "environment", "page-size"].forEach((id) => $(id).addEventListener("change", filterFleet));
  $("clear-filters").addEventListener("click", () => {
    navigate(currentURL({ search: null, team: null, environment: null, offset: null }), true);
  });
  $("refresh").addEventListener("click", loadFleet);
  $("refresh-modules").addEventListener("click", loadModules);
  $("refresh-audit").addEventListener("click", loadAudit);
  $("reload-admin").addEventListener("click", loadAdmin);
  $("admin-form").addEventListener("submit", saveAdmin);
  $("module-admin-form").addEventListener("submit", saveModuleAdmin);
  $("reload-module-admin").addEventListener("click", () => loadModuleAdmin());
  $("module-custom-policy").addEventListener("change", modulePolicyFields);
  $("add-module-tag").addEventListener("click", () => {
    if (!moduleEditable()) return;
    state.moduleTags.push({ key: "", value: "" });
    renderModuleTags();
  });
  [["add-binding", "bindings", { group: "", role: "viewer", teams: [], namespaces: [], environments: [], modules: [] }],
    ["add-approval-rule", "approvalRules", { name: "", groups: [], teams: [], namespaces: [], environments: [], modules: [] }]].forEach(([id, kind, initial]) => {
    $(id).addEventListener("click", () => {
      if (!state.admin || !adminAllowed() || state.adminSaving || state.adminConflict) return;
      state.admin[kind].push(JSON.parse(JSON.stringify(initial)));
      renderAdminRows(kind);
    });
  });
  $("add-required-tag").addEventListener("click", () => {
    if (!state.admin || !adminAllowed() || state.adminSaving || state.adminConflict) return;
    state.adminTags.push({ key: "", value: "" });
    renderAdminTags();
  });
  $("refresh-detail").addEventListener("click", () => { if (state.route?.name === "stack" && !historicalRun()) loadStack(state.route.id); });
  $("audit-filters").addEventListener("submit", (event) => {
    event.preventDefault();
    navigate(currentURL({ action: $("audit-action").value, actor: $("audit-actor").value, search: $("audit-search").value, offset: null }));
  });
  $("run-picker-toggle").addEventListener("click", () => {
    const open = $("run-picker-panel").classList.contains("hidden");
    $("run-picker-panel").classList.toggle("hidden", !open);
    $("run-picker-toggle").setAttribute("aria-expanded", String(open));
    if (open) $("run-before").focus();
  });
  $("close-run-picker").addEventListener("click", () => closeRunPicker(true));
  $("run-filter").addEventListener("submit", (event) => {
    event.preventDefault();
    const value = $("run-before").value;
    const parsed = value ? new Date(value) : null;
    if (parsed && Number.isNaN(parsed.getTime())) { $("run-picker-state").textContent = "Enter a valid local date and time."; return; }
    navigate(stackURL(state.route.id, { runBefore: parsed?.toISOString() || null, runOffset: null, run: state.run?.id || null }), true);
  });
  $("clear-run-before").addEventListener("click", () => {
    navigate(stackURL(state.route.id, { runBefore: null, runOffset: null }), true);
  });
  $("reason").addEventListener("input", () => { closeDecision(); updateActions(); });
  $("toggle-raw-plan").addEventListener("change", () => {
    if (state.loading || !state.planEvidence?.publishedPlan) return;
    state.rawPlan = $("toggle-raw-plan").checked;
    $("raw-plan").classList.toggle("hidden", !state.rawPlan);
    $("raw-plan").replaceChildren(...(state.rawPlan ? [rawPlanView(state.planEvidence.publishedPlan)] : []));
    renderResourceList();
  });
  $("request-review").addEventListener("click", () => mutate("request-review"));
  $("create-plan").addEventListener("click", () => mutate("plan"));
  $("create-drift").addEventListener("click", () => mutate("drift"));
  $("approve").addEventListener("click", () => mutate("approve"));
  $("deny").addEventListener("click", () => mutate("deny"));
  $("confirm-decision").addEventListener("click", () => {
    if (state.pendingDecision) return mutate(state.pendingDecision.action, true);
  });
  $("cancel-decision").addEventListener("click", () => closeDecision(true));
  document.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && state.pendingDecision && !state.busy) {
      event.preventDefault();
      closeDecision(true);
    }
    if (event.key === "Escape" && !$("run-picker-panel").classList.contains("hidden")) {
      event.preventDefault();
      closeRunPicker(true);
    }
  });
  $("load-metrics").addEventListener("click", loadMetrics);
  ["change-search", "include-unchanged"].forEach((id) => $(id).addEventListener(id === "change-search" ? "input" : "change", () => {
    state.changePage = 0;
    state.changeAddress = "";
    renderResourceList();
  }));
  $("logout").addEventListener("click", () => signOut());
  const tabs = [...document.querySelectorAll("[data-tab]")];
  tabs.forEach((button) => {
    button.addEventListener("keydown", (event) => {
      const visible = tabs.filter((item) => tabAvailable(item.dataset.tab));
      const index = visible.indexOf(button);
      let next;
      if (event.key === "ArrowRight") next = (index + 1) % visible.length;
      if (event.key === "ArrowLeft") next = (index - 1 + visible.length) % visible.length;
      if (event.key === "Home") next = 0;
      if (event.key === "End") next = visible.length - 1;
      if (next !== undefined) { event.preventDefault(); navigate(visible[next].getAttribute("href")); visible[next].focus(); }
    });
  });

  async function start() {
    updateSignInLink();
    updateActions();
    try {
      const me = await api("/api/v1/me");
      if (!me || !me.subject) throw new Error("The identity response did not contain a subject.");
      state.me = me;
      state.csrf = typeof me.csrfToken === "string" ? me.csrfToken : "";
      $("nav-audit").classList.toggle("hidden", me.capabilities?.audit !== true);
      $("nav-admin").classList.toggle("hidden", me.capabilities?.adminSettings !== true);
      $("tab-evidence").classList.toggle("hidden", me.capabilities?.audit !== true);
      $("identity").textContent = me.username || me.subject;
      $("identity").setAttribute("title", `Signed in: ${me.subject}`);
      $("logout").classList.remove("hidden");
      $("login").classList.add("hidden");
      setConnection(true, "Connected");
      if (!state.csrf) notice("Read-only session: the platform did not supply a CSRF token. Sign in again to enable changes.");
    } catch (error) {
      $("identity").textContent = "Not signed in";
      setConnection(false, "Session unavailable");
      notice(`Sign in with your organization identity to access the platform. ${error.message}`);
    }
    await route();
    updateActions();
  }
  start();
})();
