package devdocs

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"go.yaml.in/yaml/v3"

	"github.com/raphi011/cbs/api"
)

// The site is Scalar's page and the reference with the guides, their
// samples in them, under the header that keeps the pages to their own origin.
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
	code, header, page := get("/docs/")
	if code != http.StatusOK || !strings.Contains(header.Get("Content-Security-Policy"), "default-src 'self'") || !strings.Contains(page, `src="/docs/scalar.js"`) {
		t.Errorf("GET /docs/: %d, %v\n%s", code, header, page)
	}
	code, _, body := get("/docs/openapi.yaml")
	if code != http.StatusOK {
		t.Fatalf("GET /docs/openapi.yaml: %d", code)
	}
	type item struct {
		Post struct {
			Samples []struct{ Lang, Label, Source string } `yaml:"x-codeSamples"`
		}
	}
	var spec struct {
		Info     struct{ Description string }
		Paths    map[string]item
		Webhooks map[string]item
	}
	if err := yaml.Unmarshal([]byte(body), &spec); err != nil {
		t.Fatal(err)
	}
	if _, ok := spec.Paths["/cbs.core.v1.CoreService/PostTransaction"]; !ok {
		t.Error("the reference lost its operations")
	}
	if _, ok := spec.Paths["/cbs.ports.v1.HookService/PreCommit"]; ok {
		t.Error("the hook a tenant serves is under paths")
	}
	for _, name := range []string{"preCommit", "event"} {
		if len(spec.Webhooks[name].Post.Samples) == 0 {
			t.Errorf("webhooks: no %s with its Go sample", name)
		}
	}
	samples := spec.Paths["/cbs.core.v1.CoreService/OpenAccount"].Post.Samples
	if len(samples) != 1 || samples[0].Lang != "go" || !strings.Contains(samples[0].Source, "maker.OpenAccount(") {
		t.Errorf("OpenAccount's x-codeSamples: %+v", samples)
	}
	d := spec.Info.Description
	for _, want := range []string{"Every operation is a Connect RPC", "\n# Quickstart\n", "\n# Consuming events\n", "func signInAt("} {
		if !strings.Contains(d, want) {
			t.Errorf("info.description has no %q", want)
		}
	}
	if strings.Contains(d, "<!-- sample") {
		t.Error("info.description has a sample line left")
	}
	if code, _, body := get("/docs/scalar.js"); code != http.StatusOK || !strings.Contains(body, "createApiReference") {
		t.Errorf("GET /docs/scalar.js: %d", code)
	}
	if code, _, _ := get("/docs/guides/quickstart"); code != http.StatusNotFound {
		t.Errorf("an unknown page: %d", code)
	}
}

// A guide that names a sample that is not there, has no title or a name
// without its number is refused.
func TestRenderRefuses(t *testing.T) {
	samples := fstest.MapFS{"samples/there.go.txt": {Data: []byte("x := 1\n")}}
	for name, files := range map[string]fstest.MapFS{
		"missing sample": {"guides/01-a.md": {Data: []byte("# Title\n\n<!-- sample: there -->\n\n<!-- sample: gone -->\n")}},
		"no title":       {"guides/01-a.md": {Data: []byte("Title\n")}},
		"no number":      {"guides/1-a.md": {Data: []byte("# Title\n")}},
	} {
		if _, err := render(files, samples); err == nil {
			t.Errorf("%s: rendered", name)
		}
	}
	guides := fstest.MapFS{
		"guides/01-a.md": {Data: []byte("# A\n\n<!-- sample: there -->\n")},
		"guides/02-b.md": {Data: []byte("# B\n")},
	}
	if md, err := render(guides, samples); err != nil || md != "# A\n\n```go\nx := 1\n```\n\n# B" {
		t.Errorf("two guides, one with its sample: %q, %v", md, err)
	}
}

// A reference without info.description has nowhere to take the guides, and
// a sample on an operation that is not there, or of a sample that is not
// there, is refused.
func TestSiteRefuses(t *testing.T) {
	samples := fstest.MapFS{"samples/there.go.txt": {Data: []byte("x := 1\n")}}
	spec := []byte("openapi: 3.1.0\ninfo:\n  description: x\npaths:\n  /a.v1.S/M:\n    post:\n      operationId: a.v1.S.M\n")
	for name, c := range map[string]struct {
		spec  []byte
		shown map[string][]string
	}{
		"no description": {[]byte("openapi: 3.1.0\ninfo:\n  title: x\npaths: {}\n"), nil},
		"no operation":   {spec, map[string][]string{"a.v1.S.Gone": {"there"}}},
		"no sample":      {spec, map[string][]string{"a.v1.S.M": {"there", "gone"}}},
	} {
		if _, err := site(c.spec, "# A", samples, c.shown); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := site(spec, "# A", samples, map[string][]string{"a.v1.S.M": {"there"}, "event": {"there"}}); err != nil {
		t.Errorf("a sample on an operation and on the event: %v", err)
	}
}

// Every operation the site shows has one tag, declared with a description
// and in exactly one group of the sidebar: a tag that is not in a group is
// not shown. Every declared tag has an operation.
func TestTags(t *testing.T) {
	guides, err := render(guideFiles, sampleFiles)
	if err != nil {
		t.Fatal(err)
	}
	served, err := site(api.OpenAPI, guides, sampleFiles, operationSamples)
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Tags   []struct{ Name, Description string }
		Groups []struct {
			Name string
			Tags []string
		} `yaml:"x-tagGroups"`
		Paths map[string]map[string]struct {
			OperationID string `yaml:"operationId"`
			Tags        []string
		}
	}
	if err := yaml.Unmarshal(served, &spec); err != nil {
		t.Fatal(err)
	}
	declared, grouped, used := map[string]bool{}, map[string]int{}, map[string]bool{}
	for _, tag := range spec.Tags {
		declared[tag.Name] = tag.Description != ""
	}
	for _, g := range spec.Groups {
		for _, tag := range g.Tags {
			grouped[tag]++
		}
	}
	for _, item := range spec.Paths {
		for _, op := range item {
			if len(op.Tags) != 1 || !declared[op.Tags[0]] || grouped[op.Tags[0]] != 1 {
				t.Errorf("%s: tags %v: one tag, declared with a description in api/openapi.base.yaml and in one of its x-tagGroups", op.OperationID, op.Tags)
				continue
			}
			used[op.Tags[0]] = true
		}
	}
	for tag := range declared {
		if !used[tag] {
			t.Errorf("tag %q: no operation has it", tag)
		}
	}
}
