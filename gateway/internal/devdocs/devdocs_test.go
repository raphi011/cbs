package devdocs

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// Every page of the site is served, with the guides' samples in them and
// the header that keeps the pages to their own origin.
func TestSite(t *testing.T) {
	h, err := New()
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) (int, http.Header, string) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		body, _ := io.ReadAll(w.Result().Body)
		return w.Code, w.Result().Header, string(body)
	}
	guides, err := render(guideFiles, sampleFiles)
	if err != nil {
		t.Fatal(err)
	}
	if len(guides) != 5 {
		t.Errorf("%d guides, want 5", len(guides))
	}
	code, header, index := get("/docs/")
	if code != http.StatusOK || !strings.Contains(header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Errorf("GET /docs/: %d, %v", code, header)
	}
	for _, g := range guides {
		if !strings.Contains(index, `href="/docs/guides/`+g.Slug+`"`) {
			t.Errorf("the index does not link to %s", g.Slug)
		}
		code, _, body := get("/docs/guides/" + g.Slug)
		if code != http.StatusOK || !strings.Contains(body, "<title>"+g.Title+" · CBS docs</title>") || strings.Contains(body, "<!-- sample") {
			t.Errorf("GET guide %s: %d", g.Slug, code)
		}
	}
	// The quickstart shows the code of e2e/guides_test.go.
	if _, _, body := get("/docs/guides/quickstart"); !strings.Contains(body, "func signInAt(") {
		t.Errorf("the quickstart has no sample of e2e:\n%s", body)
	}
	for path, want := range map[string]string{"/docs/openapi.yaml": "openapi: 3.1.0", "/docs/scalar.js": "createApiReference", "/docs/reference": `src="/docs/scalar.js"`} {
		if code, _, body := get(path); code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("GET %s: %d, want a body with %q", path, code, want)
		}
	}
	if code, _, _ := get("/docs/guides/nope"); code != http.StatusNotFound {
		t.Errorf("an unknown guide: %d", code)
	}
}

// A guide that names a sample that is not there, or has no title, is not
// rendered.
func TestRenderRefuses(t *testing.T) {
	samples := fstest.MapFS{"samples/there.go.txt": {Data: []byte("x := 1\n")}}
	for name, guide := range map[string]string{
		"missing sample": "# Title\n\n<!-- sample: there -->\n\n<!-- sample: gone -->\n",
		"no title":       "Title\n",
	} {
		guides := fstest.MapFS{"guides/01-a.md": {Data: []byte(guide)}}
		if _, err := render(guides, samples); err == nil {
			t.Errorf("%s: rendered", name)
		}
	}
	guides := fstest.MapFS{"guides/1-a.md": {Data: []byte("# Title\n")}}
	if _, err := render(guides, samples); err == nil {
		t.Error("a guide whose name has no number: rendered")
	}
	guides = fstest.MapFS{"guides/01-a.md": {Data: []byte("# Title\n\n<!-- sample: there -->\n")}}
	if g, err := render(guides, samples); err != nil || !strings.Contains(g[0].HTML, "x := 1") {
		t.Errorf("a guide with its sample: %v, %v", g, err)
	}
}
