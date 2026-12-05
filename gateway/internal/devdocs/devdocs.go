// Package devdocs is the documentation site for integrators, served by the
// edge under /docs/ without a credential: the API reference, generated from
// the contracts, and the guides.
//
// The reference is api.OpenAPI rendered in the browser by Scalar's
// standalone bundle, vendored in scalar/ (@scalar/api-reference 1.87.0, MIT,
// dist/browser/standalone.js as published on npm, integrity
// sha512-nJCqFZI/tP3zkcfLeBOikyMzrYsOSg4Ra17bfqM5anHRE61HjsnEWcyonSon9doyZ1ML0RxcdEMiGV1SaclLXw==).
// The page loads nothing from another origin.
//
// A guide is Markdown in guides/. A line "<!-- sample: name -->" in it is
// replaced by the Go code of the region of that name in a file of e2e/,
// which a test there runs: `make gen` copies the regions to samples/
// (cmd/samples). A guide that names a region that is not there fails New.
package devdocs

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/a-h/templ"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"

	"github.com/raphi011/cbs/api"
)

var (
	//go:embed guides/*.md
	guideFiles embed.FS
	//go:embed samples
	sampleFiles embed.FS
	//go:embed scalar/standalone.js
	scalarJS []byte
)

// Prefix is where the site is served.
const Prefix = "/docs/"

// guide is a rendered guide. Its file is guides/<nn>-<slug>.md; nn orders
// the guides.
type guide struct {
	Slug, Title string
	HTML        string
}

// New renders the guides and returns the site's handler, for the paths
// under Prefix.
func New() (http.Handler, error) {
	guides, err := render(guideFiles, sampleFiles)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("GET "+Prefix+"{$}", page(index(guides)))
	mux.Handle("GET "+Prefix+"reference", page(reference()))
	mux.Handle("GET "+Prefix+"openapi.yaml", file("application/yaml", api.OpenAPI))
	mux.Handle("GET "+Prefix+"scalar.js", file("text/javascript", scalarJS))
	for i, g := range guides {
		mux.Handle("GET "+Prefix+"guides/"+g.Slug, page(guidePage(guides, i)))
	}
	return headers(mux), nil
}

// headers keeps the pages to their own origin: the site works without a
// network, and a script of another origin would run on the edge's.
func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// Scalar sets styles inline and loads its chunks as data: and blob:.
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; worker-src 'self' blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func page(c templ.Component) http.Handler {
	return templ.Handler(c, templ.WithContentType("text/html; charset=utf-8"))
}

func file(contentType string, body []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(body)
	})
}

var (
	guideName  = regexp.MustCompile(`^\d\d-([a-z0-9-]+)\.md$`)
	sampleLine = regexp.MustCompile(`(?m)^<!-- sample: ([a-z0-9-]+) -->$`)
)

// render reads guides/ of guideFS in the order of the names, with the
// samples of samples/ of sampleFS.
func render(guideFS, sampleFS fs.FS) ([]guide, error) {
	entries, err := fs.ReadDir(guideFS, "guides")
	if err != nil {
		return nil, err
	}
	md := goldmark.New(goldmark.WithExtensions(extension.GFM))
	var guides []guide
	for _, entry := range entries {
		m := guideName.FindStringSubmatch(entry.Name())
		if m == nil {
			return nil, fmt.Errorf("devdocs: guide %s: the name is not nn-slug.md", entry.Name())
		}
		source, err := fs.ReadFile(guideFS, path.Join("guides", entry.Name()))
		if err != nil {
			return nil, err
		}
		title, _, _ := strings.Cut(string(source), "\n")
		title, ok := strings.CutPrefix(title, "# ")
		if !ok {
			return nil, fmt.Errorf("devdocs: guide %s: the first line is not its title, as '# Title'", entry.Name())
		}
		var missing []error
		source = sampleLine.ReplaceAllFunc(source, func(line []byte) []byte {
			name := string(sampleLine.FindSubmatch(line)[1])
			code, err := fs.ReadFile(sampleFS, "samples/"+name+".go.txt")
			if err != nil {
				missing = append(missing, fmt.Errorf("devdocs: guide %s: no sample %q in e2e/ (a region // sample: %s ... // sample end, then `make gen`)", entry.Name(), name, name))
			}
			return []byte("```go\n" + string(code) + "```")
		})
		if err := errors.Join(missing...); err != nil {
			return nil, err
		}
		var html bytes.Buffer
		if err := md.Convert(source, &html); err != nil {
			return nil, fmt.Errorf("devdocs: guide %s: %w", entry.Name(), err)
		}
		guides = append(guides, guide{Slug: m[1], Title: title, HTML: html.String()})
	}
	return guides, nil
}
