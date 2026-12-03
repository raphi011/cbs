package app_test

import (
	"context"
	"testing"

	"github.com/raphi011/cbs/core/app"
)

// Until callers authenticate, Core listens on loopback only.
func TestNewRefuses(t *testing.T) {
	for name, cfg := range map[string]app.Config{
		"no database":       {Addr: "127.0.0.1:0", LedgerURL: "http://127.0.0.1:1"},
		"no ledger":         {Addr: "127.0.0.1:0", DSN: "postgres://localhost/x"},
		"all interfaces":    {Addr: "0.0.0.0:0", DSN: "postgres://localhost/x", LedgerURL: "http://127.0.0.1:1"},
		"a routable host":   {Addr: "192.0.2.1:0", DSN: "postgres://localhost/x", LedgerURL: "http://127.0.0.1:1"},
		"no port":           {Addr: "localhost", DSN: "postgres://localhost/x", LedgerURL: "http://127.0.0.1:1"},
		"empty host is all": {Addr: ":8081", DSN: "postgres://localhost/x", LedgerURL: "http://127.0.0.1:1"},
	} {
		if a, err := app.New(context.Background(), cfg); err == nil {
			a.Close()
			t.Errorf("%s: accepted", name)
		}
	}
}
