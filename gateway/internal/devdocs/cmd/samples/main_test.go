package main

import (
	"maps"
	"strings"
	"testing"
)

func TestExtract(t *testing.T) {
	got, err := extract(map[string]string{"a_test.go": `package e2e

func f() {
	// sample: open
	client := New()
	if err != nil {
		return
	}

	// sample end
	// sample: two
		x := 1
	// sample end
}
`})
	want := map[string]string{
		"open": "client := New()\nif err != nil {\n\treturn\n}\n\n",
		"two":  "x := 1\n",
	}
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("extract: %q, %v; want %q", got, err, want)
	}
}

func TestExtractRefuses(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"no end":       {"a.go": "// sample: x\ncode\n"},
		"end only":     {"a.go": "code\n// sample end\n"},
		"nested":       {"a.go": "// sample: x\n// sample: y\n// sample end\n"},
		"empty":        {"a.go": "// sample: x\n\n// sample end\n"},
		"twice":        {"a.go": "// sample: x\na\n// sample end\n", "b.go": "// sample: x\nb\n// sample end\n"},
		"bad name":     {"a.go": "// sample: X Y\na\n// sample end\n"},
		"misspelt end": {"a.go": "// sample: x\na\n// sample ends\n"},
	} {
		if _, err := extract(files); err == nil || !strings.Contains(err.Error(), "sample") {
			t.Errorf("%s: %v, want an error", name, err)
		}
	}
}
