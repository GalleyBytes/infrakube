// Package web serves the first-party, same-origin platform dashboard.
package web

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed index.html docs.html docs styles.css app.js diagram
var assets embed.FS

// Handler serves only dashboard assets. Mount API and authentication routes
// separately on the same origin; the dashboard never receives bearer tokens.
func Handler() http.Handler {
	files := http.FileServer(http.FS(assets))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; font-src 'self'; frame-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; object-src 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p := r.URL.Path
		switch {
		case p == "/guide":
			http.Redirect(w, r, "/docs", http.StatusMovedPermanently)
		case p == "/architecture":
			http.Redirect(w, r, "/diagram/index.html", http.StatusSeeOther)
		case p == "/docs/styles.css":
			files.ServeHTTP(w, r)
		case p == "/docs" || strings.HasPrefix(p, "/docs/"):
			serveDocumentation(w, r)
		case p == "/app.js" || p == "/styles.css":
			files.ServeHTTP(w, r)
		case dashboardRoute(p):
			content, _ := assets.ReadFile("index.html")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.Method == http.MethodGet {
				_, _ = w.Write(content)
			}
		case strings.HasPrefix(p, "/diagram/") && path.Clean(p) == p:
			name := strings.TrimPrefix(p, "/")
			if !fs.ValidPath(name) || strings.Contains(name, "\\") {
				http.NotFound(w, r)
				return
			}
			file, err := assets.Open(name)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			info, err := file.Stat()
			_ = file.Close()
			if err != nil || info.IsDir() {
				http.NotFound(w, r)
				return
			}
			switch path.Ext(name) {
			case ".html":
				w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self' data:; connect-src 'none'; base-uri 'none'; frame-ancestors 'self'; form-action 'none'; object-src 'none'")
				w.Header().Set("X-Frame-Options", "SAMEORIGIN")
				content, _ := assets.ReadFile(name)
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if r.Method == http.MethodGet {
					_, _ = w.Write(content)
				}
				return
			case ".js", ".css", ".woff", ".woff2", ".ttf", ".svg", ".png":
			default:
				http.NotFound(w, r)
				return
			}
			files.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func dashboardRoute(p string) bool {
	switch p {
	case "/", "/modules", "/admin", "/audit", "/architecture":
		return true
	}
	parts := strings.Split(p, "/")
	return len(parts) == 3 && (parts[1] == "stacks" || parts[1] == "modules") &&
		parts[2] != "" && parts[2] != "." && parts[2] != ".." &&
		!strings.ContainsAny(parts[2], "\\\x00")
}
