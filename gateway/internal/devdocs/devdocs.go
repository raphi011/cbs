// Package devdocs is the documentation site for integrators, served by the
// edge under /docs/ without a credential: one page of Scalar, with the rules
// of the services and the guides first and the API reference, generated
// from the contracts, after them.
//
// Scalar's standalone bundle is vendored in scalar/ (@scalar/api-reference
// 1.87.0, MIT, dist/browser/standalone.js as published on npm, integrity
// sha512-nJCqFZI/tP3zkcfLeBOikyMzrYsOSg4Ra17bfqM5anHRE61HjsnEWcyonSon9doyZ1ML0RxcdEMiGV1SaclLXw==).
// The page loads nothing from another origin.
//
// A guide is Markdown in guides/, appended in the order of the names to the
// reference's info.description, which Scalar renders with its headings in
// the sidebar. A line "<!-- sample: name -->" in it is replaced by the Go
// code of the region of that name in a file of e2e/, which a test there runs:
// `make gen` copies the regions to samples/ (cmd/samples). A guide that names
// a region that is not there fails New. The same samples are shown on the
// operations of operationSamples.
//
// What a tenant serves or receives is under the reference's webhooks, not
// its paths: the operations of cbs.ports.v1, and the event delivery of
// webhooks.yaml, which no RPC describes.
package devdocs

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/a-h/templ"
	"go.yaml.in/yaml/v3"

	"github.com/raphi011/cbs/api"
)

var (
	//go:embed guides/*.md
	guideFiles embed.FS
	//go:embed samples
	sampleFiles embed.FS
	//go:embed scalar/standalone.js
	scalarJS []byte
	//go:embed webhooks.yaml
	webhooksYAML []byte
)

// operationSamples are the samples shown on an operation's page as its Go
// code, by operationId, next to the curl call Scalar makes.
var operationSamples = map[string][]string{
	"cbs.core.v1.CoreService.OpenAccount":       {"open-account"},
	"cbs.core.v1.CoreService.PostTransaction":   {"deposit", "retry", "outcome"},
	"cbs.gateway.v1.WebhookService.AddEndpoint": {"add-endpoint"},
	"cbs.ports.v1.HookService.PreCommit":        {"hook", "hook-serve"},
	"event":                                     {"receive"},
}

// Prefix is where the site is served.
const Prefix = "/docs/"

// New returns the site's handler, for the paths under Prefix.
func New() (http.Handler, error) {
	guides, err := render(guideFiles, sampleFiles)
	if err != nil {
		return nil, err
	}
	spec, err := site(api.OpenAPI, guides, sampleFiles, operationSamples)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("GET "+Prefix+"{$}", templ.Handler(page(), templ.WithContentType("text/html; charset=utf-8")))
	mux.Handle("GET "+Prefix+"openapi.yaml", file("application/yaml", spec))
	mux.Handle("GET "+Prefix+"scalar.js", file("text/javascript", scalarJS))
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

func file(contentType string, body []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(body)
	})
}

var (
	guideName  = regexp.MustCompile(`^\d\d-[a-z0-9-]+\.md$`)
	sampleLine = regexp.MustCompile(`(?m)^<!-- sample: ([a-z0-9-]+) -->$`)
)

// render reads guides/ of guideFS in the order of the names, with the
// samples of samples/ of sampleFS, and returns them as one Markdown text.
func render(guideFS, sampleFS fs.FS) (string, error) {
	entries, err := fs.ReadDir(guideFS, "guides")
	if err != nil {
		return "", err
	}
	var guides []string
	for _, entry := range entries {
		if !guideName.MatchString(entry.Name()) {
			return "", fmt.Errorf("devdocs: guide %s: the name is not nn-slug.md", entry.Name())
		}
		source, err := fs.ReadFile(guideFS, path.Join("guides", entry.Name()))
		if err != nil {
			return "", err
		}
		// Scalar makes each guide's title an entry of the sidebar.
		if !bytes.HasPrefix(source, []byte("# ")) {
			return "", fmt.Errorf("devdocs: guide %s: the first line is not its title, as '# Title'", entry.Name())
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
			return "", err
		}
		guides = append(guides, strings.TrimSpace(string(source)))
	}
	return strings.Join(guides, "\n\n"), nil
}

// site returns the reference as the site shows it: spec with the guides
// appended to its info.description, the operations of cbs.ports.v1 and
// webhooks.yaml under webhooks, and the samples of shown, read from
// samples/ of sampleFS, on their operations. The file in api/gen stays
// without them: it is the contract clients are generated from.
func site(spec []byte, guides string, sampleFS fs.FS, shown map[string][]string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(spec, &doc); err != nil {
		return nil, fmt.Errorf("devdocs: the reference: %w", err)
	}
	root := doc.Content[0]
	description := field(field(root, "info"), "description")
	if description == nil {
		return nil, errors.New("devdocs: the reference has no info.description (api/openapi.base.yaml)")
	}
	description.Value = strings.TrimSpace(description.Value) + "\n\n" + guides + "\n"
	description.Style = yaml.LiteralStyle

	webhooks, err := moveToWebhooks(root)
	if err != nil {
		return nil, err
	}
	byID := map[string]*yaml.Node{}
	for _, items := range []*yaml.Node{field(root, "paths"), webhooks} {
		for i := 1; i < len(items.Content); i += 2 {
			for _, op := range operations(items.Content[i]) {
				if id := field(op, "operationId"); id != nil {
					byID[id.Value] = op
				}
			}
		}
	}
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(shown)) {
		op := byID[id]
		if op == nil {
			errs = append(errs, fmt.Errorf("devdocs: operationSamples: no operation %s", id))
			continue
		}
		samples := &yaml.Node{Kind: yaml.SequenceNode}
		for _, name := range shown[id] {
			code, err := fs.ReadFile(sampleFS, "samples/"+name+".go.txt")
			if err != nil {
				errs = append(errs, fmt.Errorf("devdocs: operationSamples: %s: no sample %q in e2e/", id, name))
				continue
			}
			samples.Content = append(samples.Content, mapping("lang", "go", "label", "Go: "+name, "source", string(code)))
		}
		op.Content = append(op.Content, scalar("x-codeSamples"), samples)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	return out.Bytes(), enc.Close()
}

// hookPath is the path prefix of what a tenant serves: Core is the caller.
const hookPath = "/cbs.ports.v1."

// moveToWebhooks sets root's webhooks to those of webhooks.yaml and the
// paths of hookPath, each by its method's name, such as preCommit. It also
// drops the tag of the service from every operation, which the plugin adds
// on top of the tags of the rpc.
func moveToWebhooks(root *yaml.Node) (*yaml.Node, error) {
	var file yaml.Node
	if err := yaml.Unmarshal(webhooksYAML, &file); err != nil {
		return nil, fmt.Errorf("devdocs: webhooks.yaml: %w", err)
	}
	webhooks := field(file.Content[0], "webhooks")
	paths := field(root, "paths")
	if webhooks == nil || paths == nil {
		return nil, errors.New("devdocs: the reference has no paths, or webhooks.yaml no webhooks")
	}
	kept := paths.Content[:0]
	for i := 0; i+1 < len(paths.Content); i += 2 {
		key, item := paths.Content[i], paths.Content[i+1]
		service, method, _ := strings.Cut(strings.TrimPrefix(key.Value, "/"), "/")
		// shortcut: protoc-gen-connect-openapi 0.30.0 tags every operation
		// with its service despite without-default-tags; drop this once it
		// does not.
		for _, op := range operations(item) {
			if tags := field(op, "tags"); tags != nil {
				tags.Content = slices.DeleteFunc(tags.Content, func(t *yaml.Node) bool { return t.Value == service })
			}
		}
		if !strings.HasPrefix(key.Value, hookPath) {
			kept = append(kept, key, item)
			continue
		}
		name := strings.ToLower(method[:1]) + method[1:]
		webhooks.Content = append(webhooks.Content, scalar(name), item)
	}
	paths.Content = kept
	root.Content = append(root.Content, scalar("webhooks"), webhooks)
	return webhooks, nil
}

// operations are the operations of a path item.
func operations(item *yaml.Node) []*yaml.Node {
	var ops []*yaml.Node
	for _, method := range []string{"get", "put", "post", "delete", "patch"} {
		if op := field(item, method); op != nil {
			ops = append(ops, op)
		}
	}
	return ops
}

func scalar(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

// mapping is a mapping of the keys and values in kv, in that order.
func mapping(kv ...string) *yaml.Node {
	m := &yaml.Node{Kind: yaml.MappingNode}
	for _, v := range kv {
		m.Content = append(m.Content, scalar(v))
	}
	return m
}

// field is the value of key in the mapping m, or nil.
func field(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}
