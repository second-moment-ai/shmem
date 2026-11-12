//go:build ignore

// This program generates the shmem docs site.
// Run: go run docs/generate.go
package main

import (
	"bytes"
	"flag"
	"fmt"
	"html/template"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/yuin/goldmark"
	highlighting "github.com/yuin/goldmark-highlighting/v2"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"
)

var mdExtensions = []goldmark.Extender{
	extension.GFM,
	highlighting.NewHighlighting(
		highlighting.WithStyle("monokai"),
		highlighting.WithFormatOptions(),
	),
}

var md = goldmark.New(
	goldmark.WithExtensions(mdExtensions...),
	goldmark.WithParserOptions(
		parser.WithAutoHeadingID(),
	),
)

// mdUnsafe additionally passes raw HTML through. It is used only for the legal
// pages, which rely on explicit heading IDs and a <nav> table-of-contents
// landmark for accessibility. Other pages keep the safe renderer so literal
// <placeholder> angle-bracket text (e.g. `--for <host>`) stays escaped.
var mdUnsafe = goldmark.New(
	goldmark.WithExtensions(mdExtensions...),
	goldmark.WithParserOptions(
		parser.WithAutoHeadingID(),
	),
	goldmark.WithRendererOptions(html.WithUnsafe()),
)

// rawHTMLPages render with mdUnsafe (see above).
var rawHTMLPages = map[string]bool{
	"privacy":           true,
	"self-hosted-terms": true,
	"hosted-terms":      true,
}

type Page struct {
	Title   string
	Slug    string
	Content template.HTML
	Active  string
	Base    string // URL base path, e.g. "/" or "/shmem/"
	Version string // Version string, e.g. "v0.1.13" (empty for latest)
}

type NavItem struct {
	Title string
	Href  string
	Slug  string
}

func buildNav(base string) []NavItem {
	return []NavItem{
		{Title: "Home", Href: base, Slug: "home"},
		{Title: "Get Started", Href: base + "get-started/", Slug: "get-started"},
		{Title: "Hosted", Href: base + "hosted/", Slug: "hosted"},
		{Title: "Claude app", Href: base + "claude-app/", Slug: "claude-app"},
		{Title: "Projects", Href: base + "projects/", Slug: "projects"},
		{Title: "Sharing", Href: base + "sharing/", Slug: "sharing"},
		{Title: "Reference", Href: base + "reference/", Slug: "reference"},
		{Title: "Compatibility", Href: base + "compatibility/", Slug: "compatibility"},
		{Title: "How it Works", Href: base + "how-it-works/", Slug: "how-it-works"},
		{Title: "Benchmarks", Href: base + "benchmarks/", Slug: "benchmarks"},
	}
}

// redirectRegexp matches an HTML comment like `<!-- redirect: /new-path/ -->`
// on the first non-empty line of a content file. When present, the generator
// emits a minimal meta-refresh page instead of rendering the full layout.
// This lets us rename/merge pages without breaking external bookmarks.
var redirectRegexp = regexp.MustCompile(`(?m)^\s*<!--\s*redirect:\s*(\S+?)\s*-->`)

func main() {
	basePath := flag.String("base", "/", "URL base path (e.g. /docs/v0.3.9/ for a versioned build)")
	versionFlag := flag.String("version", "", "Version string to display in navbar (e.g. v0.1.13)")
	siteFlag := flag.String("site", defaultSite, "Site origin the generated pages, llms.txt and install script point at (a local origin builds a self-contained test site)")
	outFlag := flag.String("out", "", "Output directory (default docs/dist, which `shmem docs` embeds)")
	flag.Parse()
	site := strings.TrimRight(*siteFlag, "/")

	// Ensure base path has trailing slash
	base := *basePath
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}

	nav := buildNav(base)

	root := "docs"
	distDir := filepath.Join(root, "dist")
	if *outFlag != "" {
		distDir = *outFlag
	}

	// Clean dist
	os.RemoveAll(distDir)

	// Copy static files
	copyDir(filepath.Join(root, "site", "static"), distDir)

	// Load templates
	tmplDir := filepath.Join(root, "site", "templates")
	version := *versionFlag
	funcMap := template.FuncMap{
		"nav":     func() []NavItem { return nav },
		"base":    func() string { return base },
		"version": func() string { return version },
	}

	layoutTmpl := template.Must(template.New("").Funcs(funcMap).ParseFiles(
		filepath.Join(tmplDir, "layout.html"),
		filepath.Join(tmplDir, "page.html"),
	))

	landingTmpl := template.Must(template.New("").Funcs(funcMap).ParseFiles(
		filepath.Join(tmplDir, "layout.html"),
		filepath.Join(tmplDir, "landing.html"),
	))

	// Generate landing page
	if err := renderTemplate(landingTmpl, Page{
		Title:   "shmem — Memory that understands.",
		Slug:    "home",
		Active:  "home",
		Base:    base,
		Version: version,
	}, filepath.Join(distDir, "index.html")); err != nil {
		fmt.Fprintf(os.Stderr, "landing page: %v\n", err)
		os.Exit(1)
	}

	// Generate content pages
	contentDir := filepath.Join(root, "site", "content")
	entries, err := os.ReadDir(contentDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read content dir: %v\n", err)
		os.Exit(1)
	}

	// Collect .md filenames for llms-full.txt generation
	var mdFiles []string

	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		slug := strings.TrimSuffix(entry.Name(), ".md")
		mdContent, err := os.ReadFile(filepath.Join(contentDir, entry.Name()))
		if err != nil {
			fmt.Fprintf(os.Stderr, "read %s: %v\n", entry.Name(), err)
			os.Exit(1)
		}

		// Redirect stubs: write a minimal meta-refresh page and skip layout
		// rendering + llms-full.txt inclusion. Used to keep old slugs working
		// after a page rename or merge.
		if m := redirectRegexp.FindStringSubmatch(string(mdContent)); m != nil {
			target := m[1]
			// If the target starts with "/", rewrite it relative to the site
			// base path so redirects work under versioned deploys like
			// /docs/v0.1.29/.
			if strings.HasPrefix(target, "/") {
				target = strings.TrimRight(base, "/") + target
			}
			outDir := filepath.Join(distDir, slug)
			os.MkdirAll(outDir, 0755)
			redirectHTML := fmt.Sprintf(`<!doctype html>
<html lang="en"><head>
<meta charset="utf-8">
<meta http-equiv="refresh" content="0; url=%s">
<link rel="canonical" href="%s">
<title>Redirecting…</title>
</head><body>
<p>This page has moved to <a href="%s">%s</a>.</p>
</body></html>
`, template.HTMLEscapeString(target), template.HTMLEscapeString(target), template.HTMLEscapeString(target), template.HTMLEscapeString(target))
			if err := os.WriteFile(filepath.Join(outDir, "index.html"), []byte(redirectHTML), 0644); err != nil {
				fmt.Fprintf(os.Stderr, "write redirect %s: %v\n", slug, err)
				os.Exit(1)
			}
			fmt.Printf("  generated %s/index.html (redirect → %s)\n", slug, target)
			continue
		}

		mdFiles = append(mdFiles, entry.Name())

		// Extract title from first # heading
		title := slug
		for _, line := range strings.Split(string(mdContent), "\n") {
			if strings.HasPrefix(line, "# ") {
				title = strings.TrimPrefix(line, "# ")
				break
			}
		}

		// Render markdown to HTML (legal pages allow raw HTML for explicit
		// heading IDs + the <nav> TOC landmark).
		renderer := md
		if rawHTMLPages[slug] {
			renderer = mdUnsafe
		}
		var buf bytes.Buffer
		if err := renderer.Convert(mdContent, &buf); err != nil {
			fmt.Fprintf(os.Stderr, "render %s: %v\n", entry.Name(), err)
			os.Exit(1)
		}

		outDir := filepath.Join(distDir, slug)
		os.MkdirAll(outDir, 0755)

		if err := renderTemplate(layoutTmpl, Page{
			Title:   title + " — shmem",
			Slug:    slug,
			Content: template.HTML(buf.String()),
			Active:  slug,
			Base:    base,
			Version: version,
		}, filepath.Join(outDir, "index.html")); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", slug, err)
			os.Exit(1)
		}
		fmt.Printf("  generated %s/index.html\n", slug)
	}

	// NOTE: CHANGELOG.md is deliberately NOT published. It is an internal
	// engineering document (raw per-PR history) that lives only in the private
	// repo. The public changelog will be a separate, deliberately-written
	// artifact gated on public launch — do not render CHANGELOG.md here.

	// Copy llms.txt to dist
	llmsTxtSrc := filepath.Join(contentDir, "llms.txt")
	if llmsTxtData, err := os.ReadFile(llmsTxtSrc); err == nil {
		if err := os.WriteFile(filepath.Join(distDir, "llms.txt"), llmsTxtData, 0644); err != nil {
			fmt.Fprintf(os.Stderr, "write llms.txt: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("  generated llms.txt")
	}

	// Copy scripts/install.sh into the docs dist so it gets deployed
	// alongside the docs site. The install manifest references this
	// URL; the script itself remains canonical at scripts/install.sh.
	// After deploy this is served at https://shmem.secondmoment.ai/docs/install.sh.
	// (A top-level /install.sh requires Caddy config on the EC2 host;
	// not in scope here.)
	installSrc := filepath.Join(root, "..", "scripts", "install.sh")
	if installData, err := os.ReadFile(installSrc); err == nil {
		if err := os.WriteFile(filepath.Join(distDir, "install.sh"), installData, 0755); err != nil {
			fmt.Fprintf(os.Stderr, "write install.sh: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("  generated install.sh")
	}

	// Generate llms-full.txt by concatenating all .md content files
	var fullBuf bytes.Buffer
	// Write the llms.txt header first
	if llmsTxtData, err := os.ReadFile(llmsTxtSrc); err == nil {
		fullBuf.Write(llmsTxtData)
		fullBuf.WriteString("\n\n")
	}
	for i, mdFile := range mdFiles {
		mdContent, err := os.ReadFile(filepath.Join(contentDir, mdFile))
		if err != nil {
			fmt.Fprintf(os.Stderr, "read %s for llms-full.txt: %v\n", mdFile, err)
			os.Exit(1)
		}
		if i > 0 {
			fullBuf.WriteString("\n\n")
		}
		slug := strings.TrimSuffix(mdFile, ".md")
		fullBuf.WriteString("---\n")
		fullBuf.WriteString(fmt.Sprintf("# Source: %s/docs/latest/%s/\n", defaultSite, slug))
		fullBuf.WriteString("---\n\n")
		fullBuf.Write(mdContent)
	}
	if err := os.WriteFile(filepath.Join(distDir, "llms-full.txt"), fullBuf.Bytes(), 0644); err != nil {
		fmt.Fprintf(os.Stderr, "write llms-full.txt: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("  generated llms-full.txt (%d files)\n", len(mdFiles))

	if site != defaultSite {
		if err := rewriteSite(distDir, site); err != nil {
			fmt.Fprintf(os.Stderr, "rewrite site URLs: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("  pointed site URLs at %s\n", site)
	}

	fmt.Println("done")
}

// defaultSite is the public origin every page, llms.txt, and the install
// script are written against.
const defaultSite = "https://shmem.secondmoment.ai"

// rewriteSite points every generated text file at another origin, so a
// locally served build (an unreleased branch under test) sends readers
// and agents to its own install script and pages rather than production.
func rewriteSite(dir, site string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		switch filepath.Ext(path) {
		case ".html", ".txt", ".md", ".sh", ".xml", ".json":
		default:
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out := strings.ReplaceAll(string(data), defaultSite, site)
		if out == string(data) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.WriteFile(path, []byte(out), info.Mode().Perm())
	})
}

func renderTemplate(tmpl *template.Template, data Page, outPath string) error {
	os.MkdirAll(filepath.Dir(outPath), 0755)
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "layout.html", data); err != nil {
		return err
	}
	return os.WriteFile(outPath, buf.Bytes(), 0644)
}

func copyDir(src, dst string) {
	filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relPath, _ := filepath.Rel(src, path)
		destPath := filepath.Join(dst, relPath)
		if info.IsDir() {
			return os.MkdirAll(destPath, 0755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		os.MkdirAll(filepath.Dir(destPath), 0755)
		return os.WriteFile(destPath, data, 0644)
	})
}
