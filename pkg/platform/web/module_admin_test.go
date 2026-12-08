package web

import "testing"

const moduleAdminFixture = `
const moduleSettings = (managePermissions = true) => ({
  module: "redis", revision: 2, globalRevision: 7, updatedBy: "fixture-admin", updatedAt: "2026-12-03T00:00:00Z",
  ownerGroups: ["module-owners"], editorGroups: ["module-editors"], planPolicy: null,
  globalPolicy: { allowedEngines: ["tofu"], allowedModules: ["redis", "queue"], maxChanges: 10,
    allowDeletes: false, allowReplacements: false, requiredTags: { owner: "platform" } },
  capabilities: { configurePolicy: true, managePermissions }, engines: ["tofu"], externalPolicyEnabled: true,
});
const moduleDetail = (configurePolicy = true) => ({
  name: "redis", release: "v1", engines: ["tofu"], files: [],
  capabilities: { configurePolicy },
});
`

func TestModuleAdministrationIsCapabilityGatedAndSavesOnlyThisModule(t *testing.T) {
	runDashboardScript(t, moduleAdminFixture+`
(async () => {
  const viewer = await dashboard({}, "viewer", { path: "/modules/redis" });
  assert(viewer.element("module-administration").classList.contains("hidden"));
  await viewer.element("reload-module-admin").fire("click");
  await viewer.element("module-admin-form").fire("submit");
  assert(!viewer.requests.some((r) => r.url.endsWith("/settings")), "no settings prefetch for catalog readers");
  let saved = moduleSettings(), conflict = false;
  const d = await dashboard({}, "module-owner", { path: "/modules/redis",
    response: (url, init) => {
      if (url === "/api/v1/modules/redis") return { data: moduleDetail() };
      if (url !== "/api/v1/modules/redis/settings") return;
      if (init.method === "GET") return { data: saved };
      if (conflict) return { status: 409, data: { error: "Revision changed" } };
      const body = JSON.parse(init.body);
      assert.equal(body.revision, saved.revision);
      assert.equal(body.globalRevision, saved.globalRevision);
      saved = { ...saved, ...body, revision: saved.revision + 1 };
      return { data: saved };
    } });
  assert(!d.element("module-admin-link").classList.contains("hidden"));
  assert(!d.element("module-admin-form").classList.contains("hidden"));
  assert(d.element("nav-admin").classList.contains("hidden"), "module owner is not a platform administrator");
  assert.equal(d.element("module-custom-policy").checked, false);
  assert.equal(d.element("module-policy-fields").disabled, true, "inherited disabled fields must not prevent form submission");
  assert.match(d.element("module-global-policy").textContent, /Also enforced/);
  d.element("module-custom-policy").checked = true;
  await d.element("module-custom-policy").fire("change");
  assert.equal(d.element("module-policy-fields").disabled, false);
  d.element("module-policy-max-changes").value = "3";
  d.element("module-owner-groups").value = "owners, owners, platform-owners";
  await d.element("add-module-tag").fire("click");
  const tag = d.element("module-required-tags").children[0];
  tag.children[0].children[0].value = "team"; await tag.children[0].children[0].fire("input");
  tag.children[1].children[0].value = "cache"; await tag.children[1].children[0].fire("input");
  await d.element("module-admin-form").fire("submit");
  assert.equal(d.mutations.length, 1);
  const request = d.mutations[0];
  assert.equal(request.url, "/api/v1/modules/redis/settings");
  assert.equal(request.headers["X-CSRF-Token"], "bound-csrf");
  assert.deepEqual(request.body.ownerGroups, ["owners", "platform-owners"]);
  assert.deepEqual(request.body.planPolicy, { allowedEngines: ["tofu"], allowedModules: ["redis"], maxChanges: 3,
    allowDeletes: false, allowReplacements: false, requiredTags: { team: "cache" } });
  assert.match(d.element("module-admin-revision").textContent, /Revision 3/);
  conflict = true;
  await d.element("module-admin-form").fire("submit");
  assert.match(d.element("module-admin-status").textContent, /Reload settings explicitly/);
  assert(d.element("module-admin-fields").disabled);
  await d.element("module-admin-form").fire("submit");
  assert.equal(d.mutations.length, 2, "conflict cannot trigger overwrite");
  await d.element("reload-module-admin").fire("click");
  assert.equal(d.element("module-admin-fields").disabled, false);
  conflict = false;
  d.element("module-custom-policy").checked = false;
  await d.element("module-custom-policy").fire("change");
  await d.element("module-admin-form").fire("submit");
  assert.equal(d.mutations.at(-1).body.planPolicy, null, "switch off inherits global policy");
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestModuleEditorCannotChangePermissionGroupsInTheForm(t *testing.T) {
	runDashboardScript(t, moduleAdminFixture+`
(async () => {
  let saved = moduleSettings(false);
  const d = await dashboard({}, "editor", { path: "/modules/redis", response: (url, init) => {
    if (url === "/api/v1/modules/redis") return { data: moduleDetail() };
    if (url !== "/api/v1/modules/redis/settings") return;
    if (init.method !== "GET") saved = { ...saved, ...JSON.parse(init.body), revision: saved.revision + 1 };
    return { data: saved };
  } });
  assert(d.element("module-owner-groups").disabled);
  assert(d.element("module-editor-groups").disabled);
  d.element("module-owner-groups").value = "module-editors";
  await d.element("module-admin-form").fire("submit");
  assert.deepEqual(d.mutations[0].body.ownerGroups, ["module-owners"], "disabled fields never promote editors");
  assert.deepEqual(d.mutations[0].body.editorGroups, ["module-editors"]);
  assert.equal(d.mutations[0].body.planPolicy, null);
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}

func TestModuleSettingsResponsesCannotCrossModuleNavigation(t *testing.T) {
	runDashboardScript(t, moduleAdminFixture+`
(async () => {
  let release, saving = false;
  const d = await dashboard({}, "owner", { path: "/modules/redis", response: (url, init) => {
    if (url === "/api/v1/modules/redis") return { data: moduleDetail() };
    if (url === "/api/v1/modules/queue") return { data: { name: "queue", files: [], capabilities: { configurePolicy: false } } };
    if (url !== "/api/v1/modules/redis/settings") return;
    if (init.method === "GET") return { data: moduleSettings() };
    saving = true;
    return new Promise((resolve) => { release = () => resolve({ data: { ...moduleSettings(), revision: 3 } }); });
  } });
  const pending = d.element("module-admin-form").fire("submit");
  await d.settle();
  assert(saving);
  await d.link("/modules/queue").fire("click");
  release();
  await pending;
  assert(d.element("module-administration").classList.contains("hidden"));
  assert(d.element("module-admin-link").classList.contains("hidden"));
  assert.match(d.element("module-detail").textContent, /queue/);
  await d.element("module-admin-form").fire("submit");
  assert.equal(d.mutations.length, 1);
})().catch((error) => { console.error(error); process.exitCode = 1; });
`)
}
