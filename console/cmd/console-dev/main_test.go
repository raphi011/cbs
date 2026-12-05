package main

import (
	"bytes"
	"testing"
)

// The smoke run fails on what a service logs as an error, and on nothing
// else it writes.
func TestErrorLines(t *testing.T) {
	var passed bytes.Buffer
	e := &errorLines{to: &passed}
	logs := `{"level":"INFO","msg":"serving"}` + "\n" + `{"level":"ERROR","msg":"first"}` + "\n"
	more := `{"level":"WARN","msg":"an ERROR in the text"}` + "\n" + `{"level":"ERROR","msg":"second"}` + "\n"
	for _, chunk := range []string{logs, more} {
		if n, err := e.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatal(n, err)
		}
	}
	if e.n != 2 || e.first != `{"level":"ERROR","msg":"first"}` || passed.String() != logs+more {
		t.Fatalf("%d errors, the first %q, passed on %q", e.n, e.first, passed.String())
	}
}
