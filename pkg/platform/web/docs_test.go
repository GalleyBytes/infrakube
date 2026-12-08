package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func TestDocumentationPagesAndNavigation(t *testing.T) {
	for _, page := range documentationPages {
		t.Run(page.Path, func(t *testing.T) {
			response := httptest.NewRecorder()
			Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, page.Path, nil))
			body := response.Body.String()
			if response.Code != http.StatusOK || !strings.Contains(body, "<h1>"+page.Title+"</h1>") {
				t.Fatalf("documentation page failed to render: %d", response.Code)
			}
			if strings.Contains(body, "{{") || strings.Contains(body, "<script") ||
				strings.Contains(body, ` style=`) || strings.Contains(body, ` onclick=`) {
				t.Fatal("documentation contains unresolved templates or inline executable content")
			}
			if strings.Count(body, `aria-current="page"`) != 2 ||
				!strings.Contains(body, `href="`+page.Path+`" aria-current="page"`) {
				t.Fatal("desktop and mobile menus must identify the current navigation entry")
			}
			for _, localDetail := range []string{
				"k3d-mycluster", "infrakube-search", "infrakube-catalog",
				"127.0.0.1:18080", "127.0.0.1:15556", ".local/platform/credentials.json",
				"platform-lab.py", "cache.local.small", "Lab walkthrough", "Alice", "Bob",
			} {
				if strings.Contains(body, localDetail) {
					t.Errorf("public documentation assumes a specific development deployment: %s", localDetail)
				}
			}
			ids := map[string]bool{}
			for _, match := range regexp.MustCompile(`\bid="([^"]+)"`).FindAllStringSubmatch(body, -1) {
				if ids[match[1]] {
					t.Fatalf("duplicate anchor: %s", match[1])
				}
				ids[match[1]] = true
			}
			for _, title := range page.Sections {
				id := documentationSectionID(title)
				if !strings.Contains(body, `<h2 id="`+id+`">`+title+`</h2>`) {
					t.Errorf("missing section: %s", title)
				}
			}
			for _, match := range regexp.MustCompile(`href="([^"]+)"`).FindAllStringSubmatch(body, -1) {
				href := match[1]
				if strings.HasPrefix(href, "#") && !ids[strings.TrimPrefix(href, "#")] {
					t.Errorf("broken section link: %s", href)
				}
				if strings.HasPrefix(href, "/docs") {
					u, err := url.Parse(href)
					if err != nil {
						t.Fatalf("invalid documentation link: %s", href)
					}
					target := httptest.NewRecorder()
					Handler().ServeHTTP(target, httptest.NewRequest(http.MethodGet, u.RequestURI(), nil))
					if target.Code != http.StatusOK {
						t.Errorf("broken documentation link: %s", href)
					}
					if u.Fragment != "" && !strings.Contains(target.Body.String(), `id="`+u.Fragment+`"`) {
						t.Errorf("broken documentation section: %s", href)
					}
				}
			}
			head := httptest.NewRecorder()
			Handler().ServeHTTP(head, httptest.NewRequest(http.MethodHead, page.Path, nil))
			if head.Code != http.StatusOK || head.Body.Len() != 0 {
				t.Error("documentation HEAD must not return a body")
			}
		})
	}
}

func TestDocumentationCanonicalRoutesAndPrivateTemplates(t *testing.T) {
	legacy := httptest.NewRecorder()
	Handler().ServeHTTP(legacy, httptest.NewRequest(http.MethodGet, "/guide", nil))
	if legacy.Code != http.StatusMovedPermanently || legacy.Header().Get("Location") != "/docs" {
		t.Fatal("the retired dashboard guide must redirect to documentation")
	}
	response := httptest.NewRecorder()
	Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/docs/tutorials/first-change/", nil))
	if response.Code != http.StatusMovedPermanently || response.Header().Get("Location") != "/docs/tutorials/first-change" {
		t.Fatal("documentation trailing-slash route must redirect to canonical page")
	}
	for _, path := range []string{"/docs/tutorials/lab", "/docs/tutorials/lab/"} {
		response := httptest.NewRecorder()
		Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusMovedPermanently || response.Header().Get("Location") != "/docs/tutorials/first-change" {
			t.Errorf("old tutorial link must lead to the generic tutorial: %s", path)
		}
	}
	for _, path := range []string{"/docs/missing", "/docs/lab.html", "/docs/docs.go", "/docs/../web.go", "/docs/tutorials/lab/extra"} {
		response := httptest.NewRecorder()
		Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusNotFound {
			t.Errorf("unexpected documentation exposure: %s", path)
		}
	}
	response = httptest.NewRecorder()
	Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/docs/styles.css", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Header().Get("Content-Type"), "text/css") {
		t.Fatal("documentation stylesheet unavailable")
	}
}
