package app_test

import (
	"context"
	"testing"

	"github.com/raphi011/cbs/core/app"
)

// Core has no TLS of its own and listens on loopback only; its callers
// need an issuer to be named by.
func TestNewRefuses(t *testing.T) {
	for name, cfg := range map[string]app.Config{
		"no database":       {Addr: "127.0.0.1:0", LedgerURL: "http://127.0.0.1:1", OIDCIssuer: "http://127.0.0.1:1", OIDCAudience: "console"},
		"no ledger":         {Addr: "127.0.0.1:0", DSN: "postgres://localhost/x", OIDCIssuer: "http://127.0.0.1:1", OIDCAudience: "console"},
		"no issuer":         {Addr: "127.0.0.1:0", DSN: "postgres://localhost/x", LedgerURL: "http://127.0.0.1:1", OIDCAudience: "console"},
		"no audience":       {Addr: "127.0.0.1:0", DSN: "postgres://localhost/x", LedgerURL: "http://127.0.0.1:1", OIDCIssuer: "http://127.0.0.1:1"},
		"all interfaces":    {Addr: "0.0.0.0:0", DSN: "postgres://localhost/x", LedgerURL: "http://127.0.0.1:1", OIDCIssuer: "http://127.0.0.1:1", OIDCAudience: "console"},
		"a routable host":   {Addr: "192.0.2.1:0", DSN: "postgres://localhost/x", LedgerURL: "http://127.0.0.1:1", OIDCIssuer: "http://127.0.0.1:1", OIDCAudience: "console"},
		"no port":           {Addr: "localhost", DSN: "postgres://localhost/x", LedgerURL: "http://127.0.0.1:1", OIDCIssuer: "http://127.0.0.1:1", OIDCAudience: "console"},
		"empty host is all": {Addr: ":8081", DSN: "postgres://localhost/x", LedgerURL: "http://127.0.0.1:1", OIDCIssuer: "http://127.0.0.1:1", OIDCAudience: "console"},
	} {
		if a, err := app.New(context.Background(), cfg); err == nil {
			a.Close()
			t.Errorf("%s: accepted", name)
		}
	}
}
