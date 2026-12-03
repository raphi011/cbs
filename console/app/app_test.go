package app

import (
	"context"
	"testing"

	"github.com/raphi011/cbs/devstack"
)

// Needs the Dex from `make up`: a good configuration reads its discovery
// document.
func TestNewRefuses(t *testing.T) {
	ok := Config{Addr: "127.0.0.1:0", CoreURL: "http://127.0.0.1:1", Issuer: devstack.Issuer, ClientID: devstack.ClientID, ClientSecret: devstack.ClientSecret}
	a, err := New(context.Background(), ok)
	if err != nil {
		t.Fatalf("good configuration: %v", err)
	}
	_ = a.listener.Close()
	for name, change := range map[string]func(*Config){
		"an address that is not loopback": func(c *Config) { c.Addr = "0.0.0.0:0" },
		"no Core URL":                     func(c *Config) { c.CoreURL = "" },
		"no issuer":                       func(c *Config) { c.Issuer = "" },
		"an issuer that is not there":     func(c *Config) { c.Issuer = "http://127.0.0.1:1" },
		"no client id":                    func(c *Config) { c.ClientID = "" },
		"no client secret":                func(c *Config) { c.ClientSecret = "" },
	} {
		cfg := ok
		change(&cfg)
		if a, err := New(context.Background(), cfg); err == nil {
			_ = a.listener.Close()
			t.Errorf("%s: accepted", name)
		}
	}
}
