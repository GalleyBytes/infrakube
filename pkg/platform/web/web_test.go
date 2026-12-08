package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestEmbeddedAssetsAndSecurityHeaders(t *testing.T) {
	h := Handler()
	for _, path := range []string{"/", "/app.js", "/styles.css", "/stacks/example?run=one&tab=source", "/modules", "/modules/redis", "/admin", "/audit", "/docs"} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
				t.Fatalf("asset %s: %d", path, rec.Code)
			}
			csp := rec.Header().Get("Content-Security-Policy")
			for _, rule := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "connect-src 'self'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self'"} {
				if !strings.Contains(csp, rule) {
					t.Errorf("missing CSP %s", rule)
				}
			}
			if strings.Contains(csp, "unsafe-") || rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Cache-Control") != "no-store" {
				t.Error("unsafe asset response headers")
			}
		})
	}
}

func TestDashboardKeepsGuidesInDocumentation(t *testing.T) {
	response := httptest.NewRecorder()
	Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	body := response.Body.String()
	for _, removed := range []string{`id="nav-guide"`, `id="guide-view"`, "CLI / TUI", "Current limitations", "Publishing workflow"} {
		if strings.Contains(body, removed) {
			t.Errorf("dashboard contains retired guide content: %s", removed)
		}
	}
	if !strings.Contains(body, `id="nav-docs" href="/docs"`) {
		t.Fatal("dashboard must retain a documentation link")
	}
}

func TestHandlerDoesNotShadowAPIOrAuth(t *testing.T) {
	for _, path := range []string{"/api/v1/stacks", "/auth/login", "/web.go", "/../web.go", "/index.html", "/anything", "/stacks/", "/stacks/a/unknown", "/modules/a/unknown", "/diagram/", "/diagram/../web.go", "/diagram/export-svg.py", "/diagram/does-not-exist.js"} {
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("unexpected fallback for %s: %d", path, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/", strings.NewReader("ignored")))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Error("asset handler accepted a mutation")
	}
}

func TestDiagramFramingAndLocalAssets(t *testing.T) {
	for _, path := range []string{"/diagram/index.html", "/diagram/diagram.js", "/diagram/diagram.css"} {
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("diagram asset %s: %d", path, rec.Code)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		if strings.HasSuffix(path, ".html") {
			if !strings.Contains(csp, "frame-ancestors 'self'") || !strings.Contains(csp, "font-src 'self'") || rec.Header().Get("X-Frame-Options") != "SAMEORIGIN" {
				t.Error("diagram must permit only same-origin framing and local fonts")
			}
		} else if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Error("non-HTML diagram assets must retain restrictive framing headers")
		}
		if strings.Contains(csp, "unsafe-") || strings.Contains(csp, "https:") {
			t.Error("diagram must not allow inline code or remote assets")
		}
	}
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/stacks/example", nil))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
		t.Error("SPA HEAD route did not preserve HTML semantics")
	}
}

func TestDashboardUsesSafeSameOriginSession(t *testing.T) {
	data, err := assets.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(data)
	for _, forbidden := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "localStorage", "sessionStorage", "eval(", "new Function", "Authorization", "X-Actor", "X-Infrakube-Actor", "http://", "https://", "/analyze", `$("purpose")`, `$("analysis-result")`} {
		if strings.Contains(js, forbidden) {
			t.Errorf("unsafe dashboard primitive: %s", forbidden)
		}
	}
	for _, required := range []string{`credentials: "same-origin"`, `redirect: "error"`, `headers["X-CSRF-Token"] = state.csrf`, `api("/api/v1/me")`, "textContent", "planDigest: run.planDigest", `/logs`, `/metrics`} {
		if !strings.Contains(js, required) {
			t.Errorf("missing session or workflow behavior: %s", required)
		}
	}
	html, err := assets.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	source := string(html)
	if regexp.MustCompile(`(?i)\son[a-z]+\s*=`).MatchString(source) || regexp.MustCompile(`(?i)\sstyle\s*=`).MatchString(source) {
		t.Error("inline script handler or style violates CSP")
	}
	scripts := regexp.MustCompile(`(?is)<script\b([^>]*)>(.*?)</script>`).FindAllStringSubmatch(source, -1)
	if len(scripts) != 1 || !strings.Contains(scripts[0][1], `src="/app.js"`) || strings.TrimSpace(scripts[0][2]) != "" {
		t.Error("dashboard scripts must be external same-origin files")
	}
	ids := map[string]bool{}
	for _, match := range regexp.MustCompile(`\bid="([^"]+)"`).FindAllStringSubmatch(source, -1) {
		if ids[match[1]] {
			t.Errorf("duplicate HTML ID %s", match[1])
		}
		ids[match[1]] = true
	}
	for _, match := range regexp.MustCompile(`\$\("([^"]+)"\)`).FindAllStringSubmatch(js, -1) {
		if !ids[match[1]] {
			t.Errorf("JavaScript references missing HTML element %s", match[1])
		}
	}
}

func TestAssetsOverHTTP(t *testing.T) {
	server := httptest.NewServer(Handler())
	defer server.Close()
	for path, contentType := range map[string]string{"/": "text/html", "/app.js": "javascript", "/styles.css": "text/css"} {
		response, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if !strings.Contains(response.Header.Get("Content-Type"), contentType) {
			t.Errorf("incorrect content type for %s: %s", path, response.Header.Get("Content-Type"))
		}
	}
}

func TestFleetSummaryReflectsPlatformStackStatuses(t *testing.T) {
	runDashboardScript(t, `
		(async () => {
		  const cases = [
		    { name: "verified successful fleet", statuses: ["Succeeded", "Succeeded"], ready: 2, attention: 0 },
		    { name: "case-insensitive success and existing healthy aliases", statuses: ["sUcCeEdEd", "Ready", "Healthy"], ready: 3, attention: 0 },
		    { name: "attention includes blocked denied and stale", statuses: ["Blocked", "Denied", "Stale", "Drifted", "Failed", "Error", "Degraded"], ready: 0, attention: 7 },
		    { name: "in-flight and unknown states are not terminal outcomes", statuses: ["Planning", "AwaitingApproval", "Applying", "Unknown", null], ready: 0, attention: 0 },
		    { name: "empty fleet", statuses: [], ready: 0, attention: 0 },
		  ];
		  for (const test of cases) {
		    const stacks = test.statuses.map((status, index) => ({ id: String(index), status }));
		    const { element } = await dashboard({}, "reviewer", { stacks });
		    assert.match(element("fleet-updated").textContent, /^Fetched/, test.name + " loaded real response data");
		    assert.equal(element("count-total").textContent, String(stacks.length), test.name + " total");
		    assert.equal(element("count-ready").textContent, String(test.ready), test.name + " ready");
		    assert.equal(element("count-attention").textContent, String(test.attention), test.name + " needs attention");
		  }
		})().catch((error) => { console.error(error); process.exitCode = 1; });
		`)
}
