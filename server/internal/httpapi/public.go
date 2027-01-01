package httpapi

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// The public pages on the apex host, and what search engines read. Ports of app/seo.py and of the pages in app/main.py. All of it
// tells search engines to stay away until an administrator switches public_pages_indexable on.

const blockAllRobots = "User-agent: *\nDisallow: /\n"

var (
	// The vendors' own names. ChatGPT-User and Perplexity-User act for a person and may ignore the file.
	searchBots = []string{"Googlebot", "Bingbot", "DuckDuckBot", "Applebot", "OAI-SearchBot", "ChatGPT-User", "Claude-SearchBot",
		"Claude-User", "PerplexityBot", "Perplexity-User"}
	trainingBots = []string{"GPTBot", "ClaudeBot", "anthropic-ai", "Google-Extended", "CCBot", "Applebot-Extended", "Bytespider", "meta-externalagent"}
	// "/$" is the landing page alone; "/" would open the whole host.
	allowed = []string{"Allow: /$", "Allow: /privacy", "Allow: /llms.txt", "Allow: /sitemap.xml", "Allow: /static/", "Disallow: /"}
)

func (s *Server) apex(path string) string { return "https://" + s.cfg.ApexHost + path }

// robots is the apex's robots.txt while search engines are welcome.
func (s *Server) robots() string {
	group := func(bots, rules []string) string {
		var lines []string
		for _, b := range bots {
			lines = append(lines, "User-agent: "+b)
		}
		return strings.Join(append(lines, rules...), "\n") + "\n\n"
	}
	return group(searchBots, allowed) + group(trainingBots, []string{"Disallow: /"}) + group([]string{"*"}, allowed) + "Sitemap: " + s.apex("/sitemap.xml") + "\n"
}

func (s *Server) sitemap() string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
	add := func(address, day string) {
		b.WriteString("<url><loc>")
		_ = xml.EscapeText(&b, []byte(address)) // a strings.Builder never fails
		b.WriteString("</loc>")
		if day != "" {
			b.WriteString("<lastmod>" + day + "</lastmod>")
		}
		b.WriteString("</url>")
	}
	for _, p := range [][2]string{{"/", "landing.html"}, {"/privacy", "privacy.html"}} {
		day := time.Now()
		if s.static != nil {
			if st, err := s.static.Stat(p[1]); err == nil {
				day = st.ModTime()
			}
		}
		add(s.apex(p[0]), day.UTC().Format(time.DateOnly))
	}
	if s.cfg.BlogURL != "" {
		add(s.cfg.BlogURL+"/", "")
	}
	b.WriteString("</urlset>\n")
	return b.String()
}

// llms says in words what the platform is (llmstxt.org).
func (s *Server) llms(ctx context.Context) string {
	c := s.cfg
	links := []string{
		fmt.Sprintf("- [%s home](%s): what the platform is and how to get started", c.PlatformName, s.apex("/")),
		fmt.Sprintf("- [Privacy, terms of use and acceptable use](%s): data handling and rules", s.apex("/privacy")),
	}
	if c.BlogURL != "" {
		links = append(links, "- [Blog]("+c.BlogURL+"/): release notes and write-ups")
	}
	if to := s.set.Str(ctx, "abuse_contact_email"); to != "" {
		links = append(links, "- [Report abuse](mailto:"+to+"): abuse and security reports ([security.txt](https://"+c.PlatformHost+"/.well-known/security.txt))")
	}
	return fmt.Sprintf("# %s\n\n> %s is a simple platform for running your apps. You bring one container image per app, or have Kaisen, an AI "+
		"app builder in preview, build one, and get an HTTPS address, environment variables and secrets, an optional MySQL database and an optional file-storage (Spaces) bucket, plus scheduled backups. "+
		"By default an app gets %d MiB of memory and an image of up to %d MB, with %d MB of database and %d MB of storage. "+
		"Sign-ups are approval-only.\n\n## Links\n\n", c.PlatformName, c.PlatformName, c.MemLimitMi, c.ImageBytes>>20, c.DBQuotaBytes>>20, c.StorageQuotaBytes>>20) +
		strings.Join(links, "\n") + "\n"
}

func (s *Server) indexable(r *http.Request) bool {
	return s.set.Bool(r.Context(), "public_pages_indexable")
}

// welcome lets search engines have this answer. Every other one says noindex.
func welcome(w http.ResponseWriter) {
	if h := inner(w); h != nil {
		h.indexable = true
	}
}

// robotsFile answers /robots.txt on every host.
func (s *Server) robotsFile(w http.ResponseWriter, r *http.Request, host string) {
	if host != s.cfg.ApexHost || !s.indexable(r) {
		text(w, 200, blockAllRobots)
		return
	}
	welcome(w)
	w.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(s.cfg.SEOMaxAge))
	text(w, 200, s.robots())
}

// apexPage answers for the apex host. It reports whether it did; the rest goes to the platform.
func (s *Server) apexPage(w http.ResponseWriter, r *http.Request) bool {
	open := s.indexable(r)
	switch p := r.URL.Path; p {
	case "/":
		return s.page(w, r, "landing.html", open)
	case "/privacy":
		return s.page(w, r, "privacy.html", open)
	case "/sitemap.xml", "/llms.txt":
		if !open {
			return false
		}
		welcome(w)
		w.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(s.cfg.SEOMaxAge))
		body, kind := "", "text/plain; charset=utf-8"
		if p == "/sitemap.xml" {
			body, kind = s.sitemap(), "application/xml; charset=utf-8"
		} else {
			body = s.llms(r.Context())
		}
		w.Header().Set("Content-Type", kind)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = io.WriteString(w, body)
		return true
	}
	return false
}

// htmlText is html.escape of Python: html/template's has other names for the quotes.
var htmlText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#x27;").Replace

// inScript escapes a text for a JSON string in a <script>, which it then can't close.
func inScript(text string) string {
	raw, _ := pyjson.Marshal(text, pyjson.Default) // a string always works
	return strings.NewReplacer("<", `\u003c`, ">", `\u003e`, "&", `\u0026`).Replace(string(raw[1 : len(raw)-1]))
}

// page sends one of the public pages with the settings filled in. It reports false when the frontend isn't built.
func (s *Server) page(w http.ResponseWriter, r *http.Request, name string, open bool) bool {
	if s.static == nil {
		return false
	}
	raw, err := s.static.ReadFile(name)
	if err != nil {
		return false
	}
	html := string(raw)
	if !strings.Contains(html, "{{") {
		return s.file(w, r, name, 200, "")
	}
	ctx, link, footer := r.Context(), "the platform operator", ""
	if to := htmlText(s.set.Str(ctx, "abuse_contact_email")); to != "" {
		link = `<a href="mailto:` + to + `">` + to + "</a>"
		footer = " &middot; Report abuse: " + link
	}
	meta := `<meta name="robots" content="noindex, nofollow">`
	if open {
		welcome(w)
		meta = `<meta name="robots" content="index, follow">` + "\n" + `<link rel="canonical" href="` + htmlText(s.apex(r.URL.Path)) + `">`
	}
	snow := ""
	if snowing(s.set.Bool(ctx, "holiday_snow"), time.Now()) {
		snow = `<script src="/static/snow.js" data-autostart defer></script>`
	}
	site, logo := s.apex("/"), s.apex("/static/icon-512.png")
	html = strings.NewReplacer("{{ABUSE_LINK}}", link, "{{ABUSE_FOOTER}}", footer, "{{ROBOTS_META}}", meta, "{{SITE_URL}}", htmlText(site), "{{LOGO_URL}}", htmlText(logo),
		"{{SITE_URL_JSON}}", inScript(site), "{{LOGO_URL_JSON}}", inScript(logo), "{{SNOW}}", snow).Replace(html)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Length", strconv.Itoa(len(html)))
	page(w, 200, html)
	return true
}

// securityExpires is for RFC 9116. Renew it every year: TestSecurityTxt fails 30 days before.
const securityExpires = "2027-12-23T00:00:00.000Z"

func (s *Server) securityTxt(r *request) (*response, error) {
	to := s.set.Str(r.Context(), "abuse_contact_email")
	if to == "" {
		return nil, fail(404, "No abuse contact is published.")
	}
	r.header.Set("Content-Type", "text/plain; charset=utf-8")
	r.header.Set("Cache-Control", "public, max-age=300")
	return &response{status: 200, file: []byte("Contact: mailto:" + to + "\nExpires: " + securityExpires + "\nPreferred-Languages: en\nCanonical: https://" + s.cfg.PlatformHost + "/.well-known/security.txt\n")}, nil
}
