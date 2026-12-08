package web

import "testing"

func TestAdminSettingsVisibilityEditingAndRevisionConflict(t *testing.T) {
	runDashboardScript(t, `
const settings = () => ({
  revision: 3, updatedAt: "2026-12-03T00:00:00Z", updatedBy: "admin",
  bindings: [
    { group: "platform-admins", role: "admin", teams: ["*"], namespaces: ["*"] },
    { group: "engineers", role: "operator", teams: ["payments"], namespaces: ["apps"], environments: ["dev"], modules: ["redis"] },
  ],
  approvalRules: [{ name: "dev-review", groups: ["reviewers"], modules: ["redis"], environments: ["dev"], teams: ["payments"], namespaces: ["apps"] }],
  planPolicy: { allowedEngines: ["tofu"], allowedModules: ["redis"], allowDeletes: false, allowReplacements: false, maxChanges: 10, requiredTags: { owner: "payments" } },
  modules: [{ name: "redis", release: "v1", engines: ["tofu"] }], environments: ["dev", "prod"],
  tenants: [{ team: "payments", namespace: "apps" }], bootstrapAdminGroups: ["platform-admins"], externalPolicyEnabled: true,
});
const inputs = (row) => row.children.filter((child) => child.children.length === 1).map((child) => child.children[0]);
(async () => {
  for (const options of [{}, { admin: true }]) {
    const denied = await dashboard({}, "viewer", { ...options, path: "/admin" });
    assert.equal(denied.element("nav-admin").classList.contains("hidden"), true, "audit does not imply settings access");
    assert.equal(denied.element("admin-form").classList.contains("hidden"), true);
    assert.equal(denied.element("reload-admin").classList.contains("hidden"), true);
    await denied.element("admin-form").fire("submit");
    assert(!denied.requests.some((request) => request.url === "/api/v1/admin/settings"));
  }
  let saved = settings(), conflict = false;
  const d = await dashboard({}, "admin", { path: "/admin", settingsAdmin: true,
    response: (url, init) => {
      if (url !== "/api/v1/admin/settings") return;
      if (init.method === "GET") return { data: saved };
      if (conflict) return { status: 409, data: { error: "Revision mismatch" } };
      const body = JSON.parse(init.body);
      assert.deepEqual(Object.keys(body).sort(), ["approvalRules", "bindings", "planPolicy", "revision"]);
      assert.equal(body.revision, saved.revision);
      saved = { ...saved, ...body, revision: saved.revision + 1 };
      return { data: saved };
    } });
  assert.equal(d.element("nav-admin").classList.contains("hidden"), false);
  assert.equal(d.element("admin-form").classList.contains("hidden"), false);
  assert.match(d.element("admin-status").textContent, /External policy/);
  const protectedRow = d.element("admin-bindings").children[0];
  assert.match(protectedRow.textContent, /Protected bootstrap/);
  assert(inputs(protectedRow).every((input) => input.disabled));
  assert.equal(protectedRow.children.at(-1).disabled, true);
  await protectedRow.children.at(-1).fire("click");
  assert.equal(d.element("admin-bindings").children.length, 2);
  const bindingFields = inputs(d.element("admin-bindings").children[1]);
  bindingFields[1].value = "approver";
  await bindingFields[1].fire("change");
  bindingFields[4].value = "dev, prod";
  await bindingFields[4].fire("input");
  await d.element("add-binding").fire("click");
  const added = inputs(d.element("admin-bindings").children[2]);
  added[0].value = "new-group"; await added[0].fire("input");
  await d.element("admin-bindings").children[2].children.at(-1).fire("click");
  assert.equal(d.element("admin-bindings").children.length, 2);
  const rule = inputs(d.element("admin-approval-rules").children[0]);
  rule[1].value = "reviewers, reviewers, platform-reviewers"; await rule[1].fire("input");
  d.element("policy-max-changes").value = "25";
  d.element("policy-deletes").checked = true;
  const tag = inputs(d.element("admin-required-tags").children[0]);
  tag[1].value = "platform"; await tag[1].fire("input");
  await d.element("admin-form").fire("submit");
  assert.equal(d.mutations.length, 1);
  const request = d.mutations[0];
  assert.equal(request.headers["X-CSRF-Token"], "bound-csrf");
  assert.equal(request.body.bindings[1].role, "approver");
  assert.deepEqual(request.body.bindings[1].environments, ["dev", "prod"]);
  assert.deepEqual(request.body.approvalRules[0].groups, ["reviewers", "platform-reviewers"]);
  assert.equal(request.body.planPolicy.maxChanges, 25);
  assert.equal(request.body.planPolicy.allowDeletes, true);
  assert.deepEqual(request.body.planPolicy.requiredTags, { owner: "platform" });
  assert.match(d.element("admin-status").textContent, /Settings saved/);
  assert.match(d.element("admin-revision").textContent, /Revision 4/);
  conflict = true;
  await d.element("admin-form").fire("submit");
  assert.equal(d.mutations[1].body.revision, 4, "next save uses returned revision");
  assert.match(d.element("admin-status").textContent, /Reload settings explicitly/);
  assert.equal(d.element("admin-fields").disabled, true);
  await d.element("admin-form").fire("submit");
  assert.equal(d.mutations.length, 2, "conflict cannot trigger overwrite or automatic retry");
  assert.equal(d.requests.filter((r) => r.method === "GET" && r.url === "/api/v1/admin/settings").length, 1);
  await d.element("reload-admin").fire("click");
  assert.equal(d.element("admin-fields").disabled, false);
  assert.match(d.element("admin-status").textContent, /External policy/);
  assert.equal(d.requests.filter((r) => r.method === "GET" && r.url === "/api/v1/admin/settings").length, 2);
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}
