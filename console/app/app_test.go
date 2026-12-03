package app

import (
	"testing"

	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
)

func TestNewRefuses(t *testing.T) {
	ok := Config{Addr: "127.0.0.1:0", CoreURL: "http://127.0.0.1:1", Tenant: id.New(clock.System{})}
	for name, change := range map[string]func(*Config){
		"an address that is not loopback": func(c *Config) { c.Addr = "0.0.0.0:0" },
		"no Core URL":                     func(c *Config) { c.CoreURL = "" },
		"no tenant":                       func(c *Config) { c.Tenant = id.ID{} },
	} {
		cfg := ok
		change(&cfg)
		if a, err := New(cfg); err == nil {
			_ = a.listener.Close()
			t.Errorf("%s: accepted", name)
		}
	}
}
