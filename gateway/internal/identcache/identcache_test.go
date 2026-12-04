package identcache

import (
	"testing"
	"time"

	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
)

func TestCache(t *testing.T) {
	now := clock.NewTest(time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC))
	c := New(now, time.Minute)
	tenant, other, account := id.New(now), id.New(now), id.New(now)
	k, k2 := Key{tenant, "iban", "A"}, Key{tenant, "legacy", "1"}
	e := Entry{AccountID: account, AssetCode: "EUR", EntityCode: "MAIN"}

	c.Put(k, e, c.Generation())
	c.Put(k2, e, c.Generation())
	c.Put(Key{other, "iban", "A"}, e, c.Generation())
	if got, ok := c.Get(k); !ok || got != e {
		t.Fatalf("get: %v %v", got, ok)
	}
	// An event of the account drops all its identifiers, of its tenant only.
	c.Invalidate(tenant, account)
	if _, ok := c.Get(k); ok {
		t.Error("an invalidated entry is still there")
	}
	if _, ok := c.Get(k2); ok {
		t.Error("the account's other identifier is still there")
	}
	if _, ok := c.Get(Key{other, "iban", "A"}); !ok {
		t.Error("another tenant's entry went with the invalidation")
	}

	// An answer that Core gave before an invalidation is not kept.
	g := c.Generation()
	c.Invalidate(tenant, account)
	c.Put(k, e, g)
	if _, ok := c.Get(k); ok {
		t.Error("a fill that raced an invalidation was stored")
	}
	g = c.Generation()
	c.Drop(k2)
	c.Put(k, e, g)
	if _, ok := c.Get(k); ok {
		t.Error("a fill that raced a drop was stored")
	}

	// The TTL bounds an entry whose event was lost.
	c.Put(k, e, c.Generation())
	now.Advance(time.Minute - time.Second)
	if _, ok := c.Get(k); !ok {
		t.Error("an entry went before its TTL")
	}
	now.Advance(time.Second)
	if _, ok := c.Get(k); ok {
		t.Error("an entry outlived its TTL")
	}
}
