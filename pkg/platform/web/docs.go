package web

import (
	"bytes"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
)

type documentationPage struct {
	Path, Title, Group string
	Sections           []string
}

var documentationPages = []documentationPage{
	{"/docs", "Introduction", "Overview", []string{"Manage infrastructure", "The change workflow", "Start here"}},
	{"/docs/getting-started/quick-start", "Quick start", "Getting started", []string{"Sign in", "Find a stack", "Review a plan", "Verify the result"}},
	{"/docs/getting-started/installation", "Installation", "Getting started", []string{"Prepare your environment", "Build and configure", "Start the platform", "Verify installation"}},
	{"/docs/tutorials/first-change", "Your first infrastructure change", "Tutorials", []string{"Before you begin", "Make a change", "Review and apply", "Verify the change", "Restore the configuration"}},
	{"/docs/guides/manifests", "Manifests and GitOps", "Using Infrakube", []string{"Define a stack", "Connect the source", "Deliver with GitOps"}},
	{"/docs/guides/plans", "Plans, drift and history", "Using Infrakube", []string{"Review the saved plan", "Drift checks", "Historical views"}},
	{"/docs/guides/clients", "Command line", "Using Infrakube", []string{"Set up once", "Inspect infrastructure", "Review a change", "Private certificates"}},
	{"/docs/guides/terminal", "Terminal workspace", "Using Infrakube", []string{"Open the workspace", "Find your way", "Inspect a plan", "Review and confirm"}},
	{"/docs/guides/administration", "Access and policies", "Administration", []string{"Group-based access", "Approval rules", "Global safeguards", "Module administration"}},
	{"/docs/guides/operations", "Operations and recovery", "Administration", []string{"Logs and audit", "Backups and recovery", "Monitoring", "Restricted diagnostics"}},
	{"/docs/reference/architecture", "Architecture", "Reference", []string{"Components", "Separate identity boundaries", "Isolation within an organization"}},
	{"/docs/reference/testing", "Testing and readiness", "Reference", []string{"Run the isolated suite", "What it exercises", "Read the evidence", "Staging acceptance"}},
}

var documentationTemplates = func() map[string]*template.Template {
	result := make(map[string]*template.Template, len(documentationPages))
	for _, page := range documentationPages {
		name := page.Path[strings.LastIndex(page.Path, "/")+1:]
		if page.Path == "/docs" {
			name = "introduction"
		}
		result[page.Path] = template.Must(template.New("docs.html").Funcs(template.FuncMap{
			"sectionID": documentationSectionID,
		}).ParseFS(assets, "docs.html", "docs/"+name+".html"))
	}
	return result
}()

func documentationSectionID(title string) string {
	return strings.Trim(strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, strings.ToLower(title)), "-")
}

func serveDocumentation(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimSuffix(r.URL.Path, "/")
	if p == "/docs/tutorials/lab" {
		http.Redirect(w, r, "/docs/tutorials/first-change", http.StatusMovedPermanently)
		return
	}
	tmpl, ok := documentationTemplates[p]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if p != r.URL.Path {
		http.Redirect(w, r, p, http.StatusMovedPermanently)
		return
	}
	var current documentationPage
	var previous, next *documentationPage
	for i, page := range documentationPages {
		if page.Path != p {
			continue
		}
		current = page
		if i > 0 {
			previous = &documentationPages[i-1]
		}
		if i+1 < len(documentationPages) {
			next = &documentationPages[i+1]
		}
		break
	}
	var body bytes.Buffer
	if err := tmpl.Execute(&body, struct {
		Page           documentationPage
		Pages          []documentationPage
		Previous, Next *documentationPage
	}{current, documentationPages, previous, next}); err != nil {
		slog.Error("documentation rendering failed", "path", p, "error", err)
		http.Error(w, "documentation unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method == http.MethodGet {
		_, _ = w.Write(body.Bytes())
	}
}
