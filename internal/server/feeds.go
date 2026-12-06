package server

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/CRACKRAMMER/Inkbranch/internal/content"
	"github.com/CRACKRAMMER/Inkbranch/internal/media"
	"github.com/go-chi/chi/v5"
)

func (s *Server) registerFeedRoutes() {
	s.router.Get("/api/chroma.css", s.handleChromaCSS)
	s.router.Get("/api/og", s.handleOGImage)
	s.router.Get("/llms.txt", s.handleLLMsTxt)
	s.router.Get("/llms-full.txt", s.handleLLMsFullTxt)
	s.router.Get("/sitemap.xml", s.handleSitemapXML)
	s.router.Get("/robots.txt", s.handleRobotsTxt)
}

func (s *Server) handleChromaCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(s.chromaCSS))
}

func (s *Server) handleOGImage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rawType := strings.TrimSpace(q.Get("type"))
	rawSlug := strings.TrimSpace(q.Get("slug"))
	title := strings.TrimSpace(q.Get("title"))
	desc := strings.TrimSpace(q.Get("description"))
	meta := strings.TrimSpace(q.Get("meta"))
	typeLabel := rawType

	if rawSlug != "" {
		var doc *content.Document
		if ct, ok := parseContentTypeFilter(rawType); ok {
			if d, found := s.store.GetPublished(ct, rawSlug); found {
				doc = d
			}
		} else {
			for _, ct := range content.AllTypes {
				if d, found := s.store.GetPublished(ct, rawSlug); found {
					doc = d
					break
				}
			}
		}
		if doc != nil {
			title = doc.Title
			if desc == "" {
				desc = doc.Description
			}
			typeLabel = string(doc.Type)
			if doc.Category != "" {
				typeLabel = string(doc.Type) + " / " + doc.Category
			}
			if meta == "" {
				dateStr := docEffectiveTime(doc).Format("2006-01-02")
				meta = fmt.Sprintf("%s · %d min read", dateStr, doc.ReadingMinutes)
			}
		}
	}

	if title == "" {
		title = s.cfg.SiteName
	}
	if desc == "" && rawSlug == "" {
		desc = s.cfg.SiteDescription
	}

	pngBytes, err := s.og.RenderPNG(media.OGInput{
		SiteName:    s.cfg.SiteName,
		TypeLabel:   limitRunes(typeLabel, 48),
		Title:       limitRunes(title, 120),
		Description: limitRunes(desc, 180),
		FooterMeta:  limitRunes(meta, 96),
	})
	if err != nil {
		s.logger.Error("render OG PNG failed", "error", err)
		http.Error(w, "failed to render og image", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pngBytes)
}

func (s *Server) handleLLMsTxt(w http.ResponseWriter, r *http.Request) {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", s.cfg.SiteName)
	fmt.Fprintf(&b, "> %s\n\n", s.cfg.SiteDescription)
	fmt.Fprintf(&b, "This site exposes machine-readable Markdown endpoints (`/{posts|notes|projects}/{slug}.md` and `Accept: text/markdown`).\n\n")
	fmt.Fprintf(&b, "## Endpoints\n\n")
	fmt.Fprintf(&b, "- [Full Markdown Corpus](%s/llms-full.txt): All published posts, notes, and projects concatenated in Markdown\n", s.cfg.SiteURL)
	fmt.Fprintf(&b, "- [OpenAPI 3.1 Specification](%s/api/openapi.json): Typed REST API contract\n\n", s.cfg.SiteURL)

	sections := []struct {
		heading string
		docType content.ContentType
	}{
		{"Posts", content.TypePost},
		{"Notes", content.TypeNote},
		{"Projects", content.TypeProject},
	}

	for _, sec := range sections {
		docs := s.store.ListPublished(sec.docType)
		if len(docs) == 0 {
			continue
		}
		fmt.Fprintf(&b, "## %s\n\n", sec.heading)
		for _, doc := range docs {
			if doc.SEO.NoIndex {
				continue
			}
			mdURL := s.cfg.SiteURL + doc.CanonicalURL() + ".md"
			desc := strings.ReplaceAll(strings.TrimSpace(doc.Description), "\n", " ")
			if desc != "" {
				fmt.Fprintf(&b, "- [%s](%s): %s\n", doc.Title, mdURL, desc)
			} else {
				fmt.Fprintf(&b, "- [%s](%s)\n", doc.Title, mdURL)
			}
		}
		b.WriteByte('\n')
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(b.String()))
}

func (s *Server) handleLLMsFullTxt(w http.ResponseWriter, r *http.Request) {
	docs := s.store.ListPublished("")
	var b strings.Builder
	fmt.Fprintf(&b, "# %s — Full Corpus\n\n", s.cfg.SiteName)
	fmt.Fprintf(&b, "Site: %s\n\n", s.cfg.SiteURL)

	for _, doc := range docs {
		if doc.SEO.NoIndex {
			continue
		}
		b.WriteString("================================================================================\n")
		fmt.Fprintf(&b, "TITLE: %s\n", doc.Title)
		fmt.Fprintf(&b, "TYPE: %s\n", doc.Type)
		fmt.Fprintf(&b, "URL: %s\n", s.absDocURL(doc))
		fmt.Fprintf(&b, "MARKDOWN_URL: %s.md\n", s.absDocURL(doc))
		fmt.Fprintf(&b, "PUBLISHED: %s\n", docEffectiveTime(doc).Format("2006-01-02"))
		if len(doc.Tags) > 0 {
			fmt.Fprintf(&b, "TAGS: %s\n", strings.Join(doc.Tags, ", "))
		}
		b.WriteString("--------------------------------------------------------------------------------\n\n")
		b.WriteString(strings.TrimSpace(doc.Raw))
		b.WriteString("\n\n")
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(b.String()))
}

type sitemapURLSet struct {
	XMLName xml.Name     `xml:"urlset"`
	Xmlns   string       `xml:"xmlns,attr"`
	URLs    []sitemapURL `xml:"url"`
}

type sitemapURL struct {
	Loc        string `xml:"loc"`
	LastMod    string `xml:"lastmod,omitempty"`
	ChangeFreq string `xml:"changefreq,omitempty"`
	Priority   string `xml:"priority,omitempty"`
}

func (s *Server) handleSitemapXML(w http.ResponseWriter, r *http.Request) {
	staticRoutes := []struct {
		path     string
		freq     string
		priority string
	}{
		{"/", "daily", "1.0"},
		{"/posts", "daily", "0.9"},
		{"/notes", "daily", "0.8"},
		{"/projects", "weekly", "0.8"},
		{"/series", "weekly", "0.7"},
		{"/tags", "weekly", "0.7"},
		{"/archive", "weekly", "0.6"},
		{"/graph", "weekly", "0.6"},
		{"/friends", "weekly", "0.6"},
	}

	urls := make([]sitemapURL, 0, len(staticRoutes)+32)
	for _, sr := range staticRoutes {
		urls = append(urls, sitemapURL{
			Loc:        s.cfg.SiteURL + sr.path,
			ChangeFreq: sr.freq,
			Priority:   sr.priority,
		})
	}

	for _, doc := range s.store.ListPublished("") {
		if doc.SEO.NoIndex {
			continue
		}
		urls = append(urls, sitemapURL{
			Loc:        s.absDocURL(doc),
			LastMod:    doc.UpdatedAt.UTC().Format("2006-01-02"),
			ChangeFreq: "monthly",
			Priority:   "0.8",
		})
	}

	set := sitemapURLSet{
		Xmlns: "http://www.sitemaps.org/schemas/sitemap/0.9",
		URLs:  urls,
	}

	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(set); err != nil {
		http.Error(w, "failed to encode sitemap", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) handleRobotsTxt(w http.ResponseWriter, r *http.Request) {
	body := fmt.Sprintf("User-agent: *\nAllow: /\nDisallow: /admin\nDisallow: /admin/\nDisallow: /preview/\n\nSitemap: %s/sitemap.xml\n", s.cfg.SiteURL)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func (s *Server) serveRawMarkdown(w http.ResponseWriter, _ *http.Request, doc *content.Document) {
	canonical := s.absDocURL(doc)
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Vary", "Accept")
	w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="canonical"`, canonical))
	if doc.SEO.NoIndex {
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(doc.Raw))
}

func (s *Server) absDocURL(doc *content.Document) string {
	return s.cfg.SiteURL + doc.CanonicalURL()
}

func pathParamUnescaped(r *http.Request, key string) string {
	raw := chi.URLParam(r, key)
	if raw == "" {
		raw = r.PathValue(key)
	}
	if u, err := url.PathUnescape(raw); err == nil {
		return u
	}
	return raw
}

func limitRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return strings.TrimSpace(string(r[:max-1])) + "…"
}

func (s *Server) effectiveSiteName(ctx context.Context) string {
	return s.siteSettingString(ctx, "site_name", s.cfg.SiteName)
}

func (s *Server) effectiveSiteDesc(ctx context.Context) string {
	return s.siteSettingString(ctx, "site_description", s.cfg.SiteDescription)
}

func (s *Server) siteSettingString(ctx context.Context, key, fallback string) string {
	if s.state == nil {
		return fallback
	}
	settings, err := s.state.GetAllSettings(ctx)
	if err != nil || settings == nil {
		return fallback
	}
	raw, ok := settings[key]
	if !ok || len(raw) == 0 {
		return fallback
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil && strings.TrimSpace(str) != "" {
		return strings.TrimSpace(str)
	}
	return fallback
}

func (s *Server) siteSettingBool(ctx context.Context, key string, fallback bool) bool {
	if s.state == nil {
		return fallback
	}
	settings, err := s.state.GetAllSettings(ctx)
	if err != nil || settings == nil {
		return fallback
	}
	raw, ok := settings[key]
	if !ok || len(raw) == 0 {
		return fallback
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b
	}
	return fallback
}
