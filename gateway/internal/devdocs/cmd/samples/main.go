// Command samples copies the marked regions of the e2e tests to the
// guides' samples, for `make gen`:
//
//	// sample: name
//	...code...
//	// sample end
//
// Each region becomes gateway/internal/devdocs/samples/<name>.go.txt, its
// common indentation removed. The directory holds nothing else: a region
// that is gone takes its sample with it, and the guide that names it fails.
// Run from the module's root.
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	from = "e2e"
	to   = "gateway/internal/devdocs/samples"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "samples:", err)
		os.Exit(1)
	}
}

func run() error {
	paths, err := filepath.Glob(filepath.Join(from, "*.go"))
	if err != nil {
		return err
	}
	files := map[string]string{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files[p] = string(b)
	}
	samples, err := extract(files)
	if err != nil {
		return err
	}
	old, err := filepath.Glob(filepath.Join(to, "*"))
	if err != nil {
		return err
	}
	for _, p := range old {
		if err := os.Remove(p); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	for name, code := range samples {
		if err := os.WriteFile(filepath.Join(to, name+".go.txt"), []byte(code), 0o644); err != nil {
			return err
		}
	}
	return nil
}

var start = regexp.MustCompile(`^// sample: ([a-z0-9-]+)$`)

const end = "// sample end"

// extract returns the code of each region in files (path to content), by
// its name.
func extract(files map[string]string) (map[string]string, error) {
	out := map[string]string{}
	where := map[string]string{}
	var errs []error
	for path, content := range files {
		name, first := "", 0
		var lines []string
		for i, line := range strings.Split(content, "\n") {
			at := fmt.Sprintf("%s:%d", path, i+1)
			trimmed := strings.TrimSpace(line)
			switch m := start.FindStringSubmatch(trimmed); {
			case m != nil && name != "":
				errs = append(errs, fmt.Errorf("%s: sample %q starts inside sample %q", at, m[1], name))
			case m != nil:
				name, first, lines = m[1], i+1, nil
			case trimmed == end && name == "":
				errs = append(errs, fmt.Errorf("%s: %q without a start", at, end))
			case trimmed == end:
				switch {
				case where[name] != "":
					errs = append(errs, fmt.Errorf("%s:%d: sample %q is at %s already", path, first, name, where[name]))
				case strings.TrimSpace(strings.Join(lines, "")) == "":
					errs = append(errs, fmt.Errorf("%s:%d: sample %q is empty", path, first, name))
				default:
					out[name], where[name] = dedent(lines), fmt.Sprintf("%s:%d", path, first)
				}
				name = ""
			case name != "":
				lines = append(lines, line)
			case strings.HasPrefix(trimmed, "// sample"):
				errs = append(errs, fmt.Errorf("%s: %q is not a marker: // sample: name, or %s", at, trimmed, end))
			}
		}
		if name != "" {
			errs = append(errs, fmt.Errorf("%s:%d: sample %q has no %q", path, first, name, end))
		}
	}
	return out, errors.Join(errs...)
}

// dedent removes the indentation every line that is not blank has.
func dedent(lines []string) string {
	indent, set := "", false
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		lead := l[:len(l)-len(strings.TrimLeft(l, " \t"))]
		if !set {
			indent, set = lead, true
		}
		for !strings.HasPrefix(lead, indent) {
			indent = indent[:len(indent)-1]
		}
	}
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(strings.TrimPrefix(l, indent))
		b.WriteString("\n")
	}
	return b.String()
}
