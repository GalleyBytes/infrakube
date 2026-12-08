package web

import "testing"

func TestExplicitMachineReviewEligibilityAndRouting(t *testing.T) {
	runDashboardScript(t, `
async function reviewed(overrides = {}, subject = "operator") {
  const d = await dashboard(overrides, subject, { path: "/stacks/s?run=r&tab=changes" });
  d.element("reason").value = "Request independent review of the exact plan";
  await d.element("reason").fire("input");
  return d;
}
(async () => {
  const unclaimed = await reviewed();
  assert.equal(unclaimed.element("request-review").classList.contains("hidden"), false);
  assert.equal(unclaimed.element("request-review").disabled, false);
  assert.equal(unclaimed.element("approve").disabled, true, "approval must not claim an unbound machine run");
  assert.equal(unclaimed.element("deny").disabled, false, "denial must not require a review requester");
  await unclaimed.element("approve").fire("click");
  assert.equal(unclaimed.mutations.length, 0, "approve must never silently request review");
  unclaimed.element("reason").value = "";
  await unclaimed.element("reason").fire("input");
  assert.equal(unclaimed.element("request-review").disabled, false, "comments are optional");
  unclaimed.element("reason").value = "x".repeat(1025);
  await unclaimed.element("reason").fire("input");
  assert.equal(unclaimed.element("request-review").disabled, true, "optional comments remain bounded");
  unclaimed.element("reason").value = "Request independent review of the exact plan";
  await unclaimed.element("reason").fire("input");
  await unclaimed.element("request-review").fire("click");
  assert.equal(unclaimed.mutations.length, 0, "opening inline confirmation must not submit");
  assert.equal(unclaimed.element("decision-actions").classList.contains("hidden"), true, "review confirmation replaces the original actions");
  await unclaimed.element("confirm-decision").fire("click");
  assert.equal(unclaimed.mutations.length, 1, "requesting review must not approve or execute");
  const request = unclaimed.mutations[0];
  assert.equal(request.url, "/api/v1/runs/r/request-review");
  assert.deepEqual(request.body, { planDigest: "a".repeat(64), reason: "Request independent review of the exact plan" });
  assert.equal(request.headers["X-CSRF-Token"], "bound-csrf");
  assert.equal(unclaimed.element("request-review").classList.contains("hidden"), true, "review binding is immutable");
  assert.equal(unclaimed.element("approve").disabled, true, "requester cannot approve their own binding");
  assert.match(unclaimed.element("review-status").textContent, /You requested review/);
  assert.equal(unclaimed.window.location.search, "?run=r&tab=changes", "refresh retains the exact selected run");
  for (const overrides of [
    { requestedBy: "alice" }, { status: "Planning" }, { status: "Succeeded" }, { planDigest: "" },
    { reviewRequestedBy: "other-human" },
  ]) {
    const ineligible = await reviewed(overrides);
    assert.equal(ineligible.element("request-review").classList.contains("hidden"), true);
    assert.equal(ineligible.element("request-review").disabled, true);
    await ineligible.element("request-review").fire("click");
    assert.equal(ineligible.mutations.length, 0);
  }
  const differentApprover = await reviewed({ reviewRequestedBy: "operator" }, "bob");
  assert.equal(differentApprover.element("approve").disabled, false);
  await differentApprover.element("approve").fire("click");
  await differentApprover.element("confirm-decision").fire("click");
  assert.equal(differentApprover.mutations.length, 1);
  assert.equal(differentApprover.mutations[0].url, "/api/v1/runs/r/approve");
  const historicalRun = { id: "older", stackId: "s", status: "AwaitingApproval", requestedBy: "alice", planDigest: "b".repeat(64), changes: [],
    capabilities: { approve: true, selfApprove: true, deny: true, requestReview: true } };
  const historical = await dashboard({}, "bob", { path: "/stacks/s?run=older&tab=changes",
    response: (url, init) => init.method === "GET" && url === "/api/v1/runs/older" ? { data: historicalRun }
      : url === "/api/v1/runs/older/logs" ? { data: { lines: [] } } : undefined });
  assert.equal(historical.element("run-selection").textContent, "Historical");
  historical.element("reason").value = "Approve only historical exact plan";
  await historical.element("reason").fire("input");
  for (const action of ["approve", "deny", "request-review"]) {
    await historical.element(action).fire("click");
    await historical.element("confirm-decision").fire("click");
  }
  assert.equal(historical.element("decision-panel").classList.contains("hidden"), true, "historical reviews are read-only");
  assert.equal(historical.mutations.length, 0, "historical plans cannot submit decisions");
  assert.equal(historical.window.location.search, "?run=older&tab=changes");
  const optional = await dashboard({ requestedBy: "alice" }, "bob", { path: "/stacks/s?tab=changes" });
  assert.equal(optional.element("approve").disabled, false);
  await optional.element("approve").fire("click");
  await optional.element("confirm-decision").fire("click");
  assert.equal(optional.mutations[0].body.reason, "", "approval needs no invented reason");
  const viewer = await dashboard({ requestedBy: "alice", capabilities: { approve: false, deny: false, requestReview: false } }, "viewer", { path: "/stacks/s" });
  assert.equal(viewer.element("approve").disabled, true);
  assert.equal(viewer.element("deny").disabled, true);
  assert.match(viewer.element("decision-status").textContent, /cannot decide/);
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestAuthoritativeSelfApprovalPreservesExactPlanChecks(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  for (const requestedBy of ["operator", "kubernetes-manifest"]) {
    const d = await dashboard({ requestedBy, capabilities: { approve: true, selfApprove: true, requestReview: true } }, "operator", { path: "/stacks/s" });
    assert.equal(d.element("approve").disabled, false, "explicit server eligibility permits scoped self approval");
    assert.equal(d.element("request-review").classList.contains("hidden"), true, "eligible direct approval does not require a separate claim");
    assert.match(d.element("review-status").textContent, /Self approval is permitted/);
    await d.element("approve").fire("click");
    assert.equal(d.mutations.length, 0, "self approval still requires exact-plan inline confirmation");
    assert.equal(d.element("decision-actions").classList.contains("hidden"), true, "self approval shows only confirmation actions");
    await d.element("confirm-decision").fire("click");
    assert.equal(d.mutations.length, 1);
    assert.equal(d.mutations[0].url, "/api/v1/runs/r/approve");
    assert.deepEqual(d.mutations[0].body, { planDigest: "a".repeat(64), reason: "" });
    assert.equal(d.mutations[0].headers["X-CSRF-Token"], "bound-csrf");
  }
  for (const overrides of [
    { requestedBy: "operator" },
    { requestedBy: "operator", capabilities: { selfApprove: true, approve: false } },
    { requestedBy: "operator", capabilities: { selfApprove: true } },
    { capabilities: { approve: true, selfApprove: true }, status: "Succeeded" },
    { capabilities: { approve: true, selfApprove: true }, planDigest: "" },
  ]) {
    const d = await dashboard(overrides, "operator", { path: "/stacks/s" });
    assert.equal(d.element("approve").disabled, true, "ordinary self approval, closed reviews and missing digests remain ineligible");
    await d.element("approve").fire("click");
    await d.element("confirm-decision").fire("click");
    assert.equal(d.mutations.length, 0);
  }
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestInlineDecisionCancellationAndContextChanges(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  const d = await dashboard({ requestedBy: "alice" }, "bob", { path: "/stacks/s" });
  await d.element("approve").fire("click");
  assert.equal(d.element("decision-confirmation").classList.contains("hidden"), false);
  assert.equal(d.element("decision-actions").classList.contains("hidden"), true);
  assert.match(d.element("confirmation-heading").textContent, /Approve/);
  assert.match(d.element("confirmation-effect").textContent, /exact saved plan/);
  await d.element("cancel-decision").fire("click");
  assert.equal(d.element("decision-actions").classList.contains("hidden"), false, "cancel restores the original actions");
  await d.element("confirm-decision").fire("click");
  assert.equal(d.mutations.length, 0, "cancel must not mutate");
  await d.element("approve").fire("click");
  d.element("reason").value = "Changed after confirmation opened";
  await d.element("reason").fire("input");
  assert.equal(d.element("decision-confirmation").classList.contains("hidden"), true);
  assert.equal(d.element("decision-actions").classList.contains("hidden"), false, "editing a comment restores the original actions");
  await d.element("confirm-decision").fire("click");
  assert.equal(d.mutations.length, 0, "edited comments invalidate pending confirmation");
  await d.element("approve").fire("click");
  await d.element("tab-source").fire("click");
  await d.element("confirm-decision").fire("click");
  assert.equal(d.mutations.length, 0, "navigation invalidates pending confirmation");
  await d.element("tab-changes").fire("click");
  await d.element("deny").fire("click");
  assert.equal(d.element("decision-actions").classList.contains("hidden"), true, "denial also replaces the original actions");
  assert.match(d.element("confirmation-heading").textContent, /Deny/);
  await d.element("confirm-decision").fire("keydown", { key: "Escape" });
  assert.equal(d.element("decision-confirmation").classList.contains("hidden"), true);
  assert.equal(d.element("decision-actions").classList.contains("hidden"), false, "Escape restores the original actions");
  assert.equal(d.mutations.length, 0, "Escape cancels without mutation");
  await d.element("deny").fire("click");
  await d.element("confirm-decision").fire("click");
  assert.equal(d.mutations.length, 1);
  assert.equal(d.mutations[0].url, "/api/v1/runs/r/deny");
  assert.equal(d.mutations[0].body.planDigest, "a".repeat(64));
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestSignOutUsesBoundSession(t *testing.T) {
	runDashboardScript(t, `
(async () => {
  const d = await dashboard({}, "operator", { path: "/stacks/s?run=r" });
  await d.element("logout").fire("click");
  assert.equal(d.mutations.length, 1);
  assert.equal(d.mutations[0].url, "/auth/logout");
  assert.equal(d.mutations[0].headers["X-CSRF-Token"], "bound-csrf");
  assert.equal(d.options.redirected, "/?signedOut=1");
  const denied = await dashboard({}, "operator", { response: (url) => url === "/auth/logout" ? { status: 403, data: {} } : undefined });
  await denied.element("logout").fire("click");
  assert.equal(denied.options.redirected, undefined, "do not claim a rejected sign-out succeeded");
  assert.match(denied.element("notice").textContent, /Unable to sign out/);
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}
