(function () {
  "use strict";

  var overview = {
    w: 1800, h: 1730,
    frames: [
      { id: "cluster", x: 350, y: 270, w: 1410, h: 1180, label: "Kubernetes cluster", labelY: 307 },
      { id: "control-plane", x: 390, y: 340, w: 820, h: 200, label: "Infrakube service / one process", labelX: 830, labelY: 377 }
    ],
    nodes: [
      { id: "clients", x: 60, y: 90, w: 250, h: 90, c: "blue", label: ["Clients", "Browser / CLI / TUI"] },
      { id: "identity", x: 1450, y: 90, w: 280, h: 90, c: "violet", label: ["OIDC provider"] },
      { id: "api", x: 440, y: 410, w: 260, h: 90, c: "blue", label: ["HTTP API"] },
      { id: "controller", x: 880, y: 410, w: 280, h: 90, c: "blue", label: ["Controller / scheduler"] },
      { id: "controller-sa", x: 870, y: 590, w: 300, h: 90, c: "violet", label: ["Controller identity", "ServiceAccount"] },
      { id: "controller-rbac", x: 1360, y: 590, w: 330, h: 90, c: "violet", label: ["Controller RBAC", "Role + RoleBinding"] },
      { id: "database", x: 60, y: 710, w: 250, h: 90, c: "yellow", label: ["PostgreSQL"] },
      { id: "worker-rbac", x: 440, y: 800, w: 300, h: 90, c: "violet", label: ["Worker RBAC", "Role + RoleBinding"] },
      { id: "kubernetes", x: 880, y: 800, w: 280, h: 90, c: "gray", label: ["Kubernetes API"] },
      { id: "stacks", x: 1360, y: 800, w: 330, h: 90, c: "gray", label: ["Stack resources", "Custom resources / CRD"] },
      { id: "managed", x: 1360, y: 930, w: 330, h: 80, c: "green", label: ["Managed K8s resources", "Module-defined"] },
      { id: "worker-sa", x: 440, y: 1050, w: 300, h: 90, c: "violet", label: ["Worker ServiceAccount"] },
      { id: "workers", x: 880, y: 1050, w: 280, h: 90, c: "green", label: ["Worker Jobs / Pods", "Terraform / OpenTofu"] },
      { id: "secrets", x: 1360, y: 1050, w: 330, h: 90, c: "red", label: ["Namespace Secrets", "Input + runtime secrets"] },
      { id: "state", x: 440, y: 1300, w: 300, h: 90, c: "yellow", label: ["State PVC", "Native engine state"] },
      { id: "catalog", x: 1360, y: 1300, w: 330, h: 90, c: "yellow", label: ["Module ConfigMap", "Approved code + locks"] },
      { id: "provider-identity", x: 60, y: 1300, w: 250, h: 90, c: "violet", label: ["Provider identity", "Cloud IAM / credentials"] },
      { id: "infrastructure", x: 880, y: 1540, w: 280, h: 90, c: "green", label: ["Cloud resources", "Provider API"] }
    ],
    edges: [
      { id: "sign-in", from: "clients", to: "identity", pts: [[185, 90], [185, 45], [1590, 45], [1590, 90]], label: "Sign in", lx: 900, ly: 28 },
      { id: "https", from: "clients", to: "api", pts: [[310, 135], [570, 135], [570, 410]], label: "HTTPS", lx: 590, ly: 240, anchor: "start" },
      { id: "oidc", from: "api", to: "identity", pts: [[700, 430], [760, 430], [760, 220], [1590, 220], [1590, 180]], label: "Discovery + keys", lx: 1150, ly: 200 },
      { id: "metadata", from: "api", to: "database", pts: [[440, 455], [325, 455], [325, 755], [310, 755]], label: "Metadata + approvals", lx: 180, ly: 690 },
      { id: "scheduling", from: "controller", to: "database", pts: [[880, 455], [830, 455], [830, 570], [350, 570], [350, 740], [310, 740]], label: "Runs + scheduling", lx: 590, ly: 550 },
      { id: "controller-identity", from: "controller", to: "controller-sa", pts: [[1020, 500], [1020, 590]], dash: true, label: "Runs as", lx: 1040, ly: 560, anchor: "start" },
      { id: "controller-binding", from: "controller-sa", to: "controller-rbac", pts: [[1170, 635], [1360, 635]], dash: true, label: "Bound to", lx: 1265, ly: 615 },
      { id: "controller-api", from: "controller-sa", to: "kubernetes", pts: [[1020, 680], [1020, 800]], label: "List / status / Jobs", lx: 1000, ly: 765, anchor: "end" },
      { id: "controller-grant", from: "controller-rbac", to: "kubernetes", pts: [[1525, 680], [1525, 720], [1140, 720], [1140, 800]], dash: true, label: "Authorizes", lx: 1365, ly: 700 },
      { id: "stacks", from: "kubernetes", to: "stacks", pts: [[1160, 845], [1360, 845]], label: "Read / status", lx: 1260, ly: 825 },
      { id: "managed", from: "kubernetes", to: "managed", pts: [[1160, 870], [1250, 870], [1250, 970], [1360, 970]], label: "CRUD", lx: 1305, ly: 950 },
      { id: "start", from: "kubernetes", to: "workers", pts: [[1020, 890], [1020, 1050]], label: "Jobs / Pods", lx: 1040, ly: 985, anchor: "start" },
      { id: "worker-identity", from: "workers", to: "worker-sa", pts: [[880, 1095], [740, 1095]], dash: true, label: "Runs as", lx: 810, ly: 1075 },
      { id: "worker-binding", from: "worker-sa", to: "worker-rbac", pts: [[490, 1050], [490, 890]], dash: true, label: "Bound to", lx: 510, ly: 1000, anchor: "start" },
      { id: "worker-api", from: "worker-sa", to: "kubernetes", pts: [[590, 1050], [590, 955], [930, 955], [930, 890]], label: "Token + scoped RBAC", lx: 735, ly: 935 },
      { id: "worker-grant", from: "worker-rbac", to: "kubernetes", pts: [[740, 845], [880, 845]], dash: true, label: "Authorizes", lx: 810, ly: 825 },
      { id: "results", from: "workers", to: "database", pts: [[880, 1125], [800, 1125], [800, 1180], [325, 1180], [325, 775], [310, 775]], label: "Scoped DB login", lx: 590, ly: 1165 },
      { id: "secret-inputs", from: "kubernetes", to: "secrets", pts: [[1160, 880], [1210, 880], [1210, 1025], [1500, 1025], [1500, 1050]], label: "GET allowed names", lx: 1280, ly: 915, anchor: "start" },
      { id: "secret-injection", from: "secrets", to: "workers", pts: [[1360, 1125], [1160, 1125]], label: "Pod injection", lx: 1260, ly: 1165 },
      { id: "modules", from: "catalog", to: "workers", pts: [[1360, 1345], [1230, 1345], [1230, 1200], [1120, 1200], [1120, 1140]], label: "Read-only mount", lx: 1250, ly: 1285, anchor: "start" },
      { id: "state", from: "workers", to: "state", pts: [[930, 1140], [930, 1235], [590, 1235], [590, 1300]], label: "Read / write", lx: 750, ly: 1215 },
      { id: "federation", from: "worker-sa", to: "provider-identity", pts: [[440, 1095], [365, 1095], [365, 1495], [185, 1495], [185, 1390]], dash: true, label: "Federation, if configured", lx: 580, ly: 1475 },
      { id: "provider-grant", from: "provider-identity", to: "infrastructure", pts: [[310, 1345], [335, 1345], [335, 1585], [880, 1585]], dash: true, label: "Provider permissions", lx: 600, ly: 1565 },
      { id: "providers", from: "workers", to: "infrastructure", pts: [[1080, 1140], [1080, 1540]], label: "Provider API calls", lx: 1100, ly: 1475, anchor: "start" }
    ],
    notes: [
      { x: 380, y: 1690, t: "Solid: calls / data. Dashed: identity / permission grants; federation requires deployment configuration." }
    ]
  };

  var specs = { overview: overview };
  window.diagramSpecs = specs;
  function render() {
    Object.keys(specs).forEach(function (id) { window.draw(document.getElementById(id), specs[id]); });
    document.documentElement.dataset.rendered = "true";
  }
  var themeButton = document.getElementById("theme-toggle");
  function syncThemeButton() {
    var dark = getComputedStyle(document.documentElement).colorScheme === "dark";
    themeButton.textContent = dark ? "Light theme" : "Dark theme";
    themeButton.setAttribute("aria-label", dark ? "Switch to light theme" : "Switch to dark theme");
  }
  themeButton.addEventListener("click", function () {
    var dark = getComputedStyle(document.documentElement).colorScheme === "dark";
    document.documentElement.dataset.theme = dark ? "light" : "dark";
    syncThemeButton();
  });
  window.matchMedia("(prefers-color-scheme: dark)").addEventListener("change", syncThemeButton);
  syncThemeButton();
  document.fonts.ready.then(render);
})();
