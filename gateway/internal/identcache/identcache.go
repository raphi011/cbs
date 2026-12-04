// Package identcache keeps the accounts that identifiers name, so that a
// rail adapter does not ask Core for every payment. Core checks the
// account's status again when the payment is booked, and the adapter drops
// an entry Core contradicts; that the identifier still names the account
// nobody checks until the event of its move or the TTL (G167).
//
// Only an answer that lets a payment be booked is worth keeping: an active
// account that takes credits. An entry goes when Core says the account's
// identifiers changed (account.identifier_assigned, which also follows a
// move, and account.identifier_retired), and after the TTL at the latest,
// which bounds what a lost event costs.
package identcache

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
)

const (
	DefaultTTL = 5 * time.Minute
	// maxEntries bounds the memory.
	// shortcut: a full cache is emptied, not evicted by age; an LRU when a
	// tenant has more identifiers in use within a TTL than this.
	maxEntries = 100_000
	// publicTopics are the topics without personal fields, of every tenant:
	// the events name the account, which is all that is needed here.
	publicTopics = `^cbs\.[0-9a-f-]+\.events$`
)

type Key struct {
	TenantID    id.ID
	Type, Value string
}

// Entry is what Core answered for an identifier.
type Entry struct {
	AccountID             id.ID
	AssetCode, EntityCode string
}

type stored struct {
	Entry
	until time.Time
}

type Cache struct {
	clock clock.Clock
	ttl   time.Duration

	mu         sync.Mutex
	generation uint64
	entries    map[Key]stored
}

func New(c clock.Clock, ttl time.Duration) *Cache {
	if ttl == 0 {
		ttl = DefaultTTL
	}
	return &Cache{clock: c, ttl: ttl, entries: map[Key]stored{}}
}

func (c *Cache) Get(k Key) (Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.entries[k]
	if ok && !c.clock.Now().Before(s.until) {
		delete(c.entries, k)
		ok = false
	}
	return s.Entry, ok
}

// Generation is read before Core is asked and given to Put with the answer.
func (c *Cache) Generation() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation
}

// Put keeps an answer, unless an entry was invalidated since generation
// was read: the answer may be from before the change that event told of.
func (c *Cache) Put(k Key, e Entry, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return
	}
	if len(c.entries) >= maxEntries {
		clear(c.entries)
	}
	c.entries[k] = stored{Entry: e, until: c.clock.Now().Add(c.ttl)}
}

// Drop removes one entry: Core contradicted it.
func (c *Cache) Drop(k Key) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, k)
	c.generation++
}

// Invalidate removes every entry that names the account.
func (c *Cache) Invalidate(tenantID, accountID id.ID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	// shortcut: a scan of all entries per event; an index by account when
	// identifier events are frequent enough to show in a profile.
	for k, s := range c.entries {
		if k.TenantID == tenantID && s.AccountID == accountID {
			delete(c.entries, k)
		}
	}
}

// Run invalidates by the identifier events of every tenant until ctx ends.
// It reads what was published since it started, without a consumer group:
// the cache was empty then, and every process has a cache of its own.
func (c *Cache) Run(ctx context.Context, brokers []string, metadataInterval time.Duration) error {
	kafka, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ConsumeRegex(), kgo.ConsumeTopics(publicTopics),
		// Also for a tenant whose topic is found later.
		kgo.ConsumeResetOffset(kgo.NewOffset().AfterMilli(time.Now().UnixMilli())),
		kgo.MetadataMaxAge(metadataInterval), kgo.MetadataMinAge(metadataInterval),
	)
	if err != nil {
		return err
	}
	defer kafka.Close()
	for {
		fetches := kafka.PollFetches(ctx)
		if ctx.Err() != nil {
			return nil
		}
		// The client tries again by itself; meanwhile the TTL is the bound.
		fetches.EachError(func(topic string, partition int32, err error) {
			slog.WarnContext(ctx, "identcache: read the topic", "topic", topic, "partition", partition, "error", err)
		})
		fetches.EachRecord(func(r *kgo.Record) {
			var e eventsv1.Event
			if proto.Unmarshal(r.Value, &e) != nil {
				return
			}
			var account string
			switch p := e.Payload.(type) {
			case *eventsv1.Event_AccountIdentifierAssigned:
				account = p.AccountIdentifierAssigned.AccountId
				// A move: the entry names the account it left.
				c.invalidate(e.TenantId, p.AccountIdentifierAssigned.PreviousAccountId)
			case *eventsv1.Event_AccountIdentifierRetired:
				account = p.AccountIdentifierRetired.AccountId
			}
			c.invalidate(e.TenantId, account)
		})
	}
}

func (c *Cache) invalidate(tenantID, accountID string) {
	t, err := id.Parse(tenantID)
	a, err2 := id.Parse(accountID)
	if err == nil && err2 == nil {
		c.Invalidate(t, a)
	}
}
