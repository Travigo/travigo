package mcpserver

import (
	"embed"
	"html/template"
	"net/http"
	"os"
)

//go:embed pages/*.html
var pages embed.FS

func registerPublicPages(mux *http.ServeMux) {
	for path, title := range map[string]string{"about": "Public transport in ChatGPT", "support": "Support", "privacy": "Privacy notice", "terms": "Terms of use"} {
		page := template.Must(template.ParseFS(pages, "pages/layout.html", "pages/"+path+".html"))
		mux.HandleFunc("GET /"+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
			w.Header().Set("Referrer-Policy", "no-referrer")
			// Cloudflare email obfuscation requires JavaScript, which these pages disallow.
			w.Header().Set("Cache-Control", "no-transform")
			_ = page.ExecuteTemplate(w, "layout.html", title)
		})
	}
	if token := os.Getenv("OPENAI_APPS_CHALLENGE"); token != "" {
		mux.HandleFunc("GET /.well-known/openai-apps-challenge", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(token))
		})
	}
}
