package webhooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/gateway/gatewaytest"
	"github.com/raphi011/cbs/gateway/internal/relay"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/signing"
	"github.com/raphi011/cbs/platform/testdb"
)

const broker = "localhost:19092"

// request is one attempt as the receiver saw it.
type request struct {
	path, eventID, timestamp string
	event                    *eventsv1.Event
}

// env is a Gateway database, a tenant with its two topics, a receiver, and
// the service when it runs.
type env struct {
	t                  *testing.T
	pool               *pgxpool.Pool
	queue              *Queue
	wrapper            signing.Wrapper
	keys               map[string]Endpoint // by the endpoint's path
	clock              *clock.Test
	tenant             id.ID
	public, restricted string
	producer           *kgo.Client
	receiver           *httptest.Server
	group              string

	mu       sync.Mutex
	requests []request
	fail     map[string]bool // event ids the receiver answers 500 to

	stop func()
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, clock: clock.NewTest(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)), fail: map[string]bool{}, keys: map[string]Endpoint{}}
	e.pool = testdb.Pool(t, gatewaytest.DSN(gatewaytest.New(t), "gateway_app"))
	var err error
	if e.wrapper, err = signing.NewWrapper(bytes.Repeat([]byte{7}, 32)); err != nil {
		t.Fatal(err)
	}
	if e.queue, err = Open(e.pool, e.wrapper); err != nil {
		t.Fatal(err)
	}
	e.tenant = id.New(clock.System{})
	e.group = "test-" + e.tenant.String()
	e.public, e.restricted = relay.Topics(e.tenant.String())
	if e.producer, err = kgo.NewClient(kgo.SeedBrokers(broker), kgo.AllowAutoTopicCreation(), kgo.ProducerLinger(0)); err != nil {
		t.Fatal(err)
	}
	e.receiver = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// Signed with the key of the endpoint it is sent to, and no other.
		e.mu.Lock()
		key := e.keys[r.URL.Path]
		e.mu.Unlock()
		if err := Verify(key.PublicKey, r.Header, body); err != nil || r.Header.Get(HeaderKeyID) != key.KeyID {
			t.Errorf("a delivery to %s that does not verify with its endpoint's key: %v, key id %q", r.URL.Path, err, r.Header.Get(HeaderKeyID))
		}
		var event eventsv1.Event
		if err := protojson.Unmarshal(body, &event); err != nil || event.EventId != r.Header.Get(HeaderID) {
			t.Errorf("the body of delivery %s: %v, %s", r.Header.Get(HeaderID), err, body)
		}
		e.mu.Lock()
		e.requests = append(e.requests, request{r.URL.Path, event.EventId, r.Header.Get(HeaderTimestamp), &event})
		fail := e.fail[event.EventId]
		e.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(func() {
		if e.stop != nil {
			e.stop()
		}
		e.receiver.Close()
		req := kmsg.NewPtrDeleteTopicsRequest()
		req.TopicNames, req.TimeoutMillis = []string{e.public, e.restricted}, 10_000
		for _, topic := range req.TopicNames {
			rt := kmsg.NewDeleteTopicsRequestTopic()
			rt.Topic = new(topic)
			req.Topics = append(req.Topics, rt)
		}
		if _, err := req.RequestWith(context.Background(), e.producer); err != nil {
			t.Logf("delete the test's topics: %v", err)
		}
		e.producer.Close()
	})
	return e
}

// start runs the service; the returned function stops it and waits.
func (e *env) start(schedule ...time.Duration) {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, e.pool, Config{
			Brokers: []string{broker}, Group: e.group, Wrapper: e.wrapper, Clock: e.clock, AllowPrivate: true,
			Schedule: schedule, MetadataInterval: 200 * time.Millisecond,
		})
	}()
	e.stop = func() {
		cancel()
		if err := <-done; err != nil {
			e.t.Errorf("the service: %v", err)
		}
		e.stop = nil
	}
}

func (e *env) endpoint(path string, restricted bool) id.ID {
	e.t.Helper()
	added, err := e.queue.AddEndpoint(context.Background(), e.clock, e.tenant, e.receiver.URL+path, restricted, true)
	if err != nil {
		e.t.Fatal(err)
	}
	e.mu.Lock()
	for other, key := range e.keys {
		if key.KeyID == added.KeyID {
			e.t.Errorf("the endpoints %s and %s share the signing key %s", other, path, key.KeyID)
		}
	}
	e.keys[path] = added
	e.mu.Unlock()
	endpointID := added.ID
	return endpointID
}

func (e *env) event(key string) *eventsv1.Event {
	return &eventsv1.Event{EventId: id.New(clock.System{}).String(), Type: "account.blocked", SchemaVersion: 1, TenantId: e.tenant.String(), AggregateId: key, CorrelationId: "c"}
}

// produce writes the events to a topic under their aggregate id as the key.
func (e *env) produce(topic string, events ...*eventsv1.Event) {
	e.t.Helper()
	for _, ev := range events {
		value, err := proto.Marshal(ev)
		if err != nil {
			e.t.Fatal(err)
		}
		if err := e.producer.ProduceSync(context.Background(), &kgo.Record{Topic: topic, Key: []byte(ev.AggregateId), Value: value}).FirstErr(); err != nil {
			e.t.Fatal(err)
		}
	}
}

// received is the event ids a path was sent, in order, every attempt.
func (e *env) received(path string) (ids []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.requests {
		if r.path == path {
			ids = append(ids, r.eventID)
		}
	}
	return ids
}

func (e *env) eventually(what string, ok func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func ids(events ...*eventsv1.Event) (out []string) {
	for _, ev := range events {
		out = append(out, ev.EventId)
	}
	return out
}

// An endpoint gets the events of its tenant's topic, the restricted one
// those of the restricted topic, each once, signed, as the event's JSON.
func TestDelivery(t *testing.T) {
	e := newEnv(t)
	e.endpoint("/public", false)
	e.endpoint("/restricted", true)
	e.start()

	a1, a2, b1 := e.event("a"), e.event("a"), e.event("b")
	a1.Payload = &eventsv1.Event_AccountBlocked{AccountBlocked: &eventsv1.AccountBlocked{}}
	// Another tenant's event on this tenant's topic reaches no one, the
	// other tenant's endpoint neither.
	stranger := id.New(clock.System{})
	if _, err := e.queue.AddEndpoint(context.Background(), e.clock, stranger, e.receiver.URL+"/stranger", false, true); err != nil {
		t.Fatal(err)
	}
	other := e.event("a")
	other.TenantId = stranger.String()
	e.produce(e.public, a1, a1, other, a2, b1) // a1 twice, as after a relay that was killed
	if err := e.producer.ProduceSync(context.Background(), &kgo.Record{Topic: e.public, Key: []byte("a"), Value: []byte("not an event")}).FirstErr(); err != nil {
		t.Fatal(err)
	}
	r1 := e.event("a")
	e.produce(e.restricted, r1)
	last := e.event("a")
	e.produce(e.public, last)

	e.eventually("the deliveries", func() bool {
		return slices.Contains(e.received("/public"), last.EventId) && len(e.received("/restricted")) == 1 && slices.Contains(e.received("/public"), b1.EventId)
	})
	e.stop()
	got := e.received("/public")
	if a := slices.DeleteFunc(slices.Clone(got), func(s string) bool { return s == b1.EventId }); !slices.Equal(a, ids(a1, a2, last)) || len(got) != 4 {
		t.Errorf("the public endpoint got %v, want %v in this order and %s", got, ids(a1, a2, last), b1.EventId)
	}
	if got := e.received("/stranger"); len(got) != 0 {
		t.Errorf("the other tenant's endpoint got %v", got)
	}
	if got := e.received("/restricted"); !slices.Equal(got, ids(r1)) {
		t.Errorf("the restricted endpoint got %v, want %v", got, ids(r1))
	}
	e.mu.Lock()
	for _, r := range e.requests {
		if r.eventID == a1.EventId && !proto.Equal(r.event, a1) {
			t.Errorf("the event as delivered: %v, as published: %v", r.event, a1)
		}
		if r.timestamp != fmt.Sprint(e.clock.Now().Unix()) {
			t.Errorf("timestamp %s, want the clock's %d", r.timestamp, e.clock.Now().Unix())
		}
	}
	e.mu.Unlock()

	// A delivered event is not kept, and no tenant reads without its id.
	var kept int
	if err := e.pool.QueryRow(context.Background(), "SELECT count(*) FROM webhook_deliveries").Scan(&kept); err == nil {
		t.Errorf("gateway_app read %d deliveries without a tenant", kept)
	}
	tx, err := e.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), "SELECT set_config('cbs.tenant_id', $1, true)", e.tenant.String()); err != nil {
		t.Fatal(err)
	}
	var delivered int
	if err := tx.QueryRow(context.Background(), "SELECT count(*) FILTER (WHERE event IS NOT NULL), count(*) FROM webhook_deliveries").Scan(&kept, &delivered); err != nil || kept != 0 || delivered != 5 {
		t.Errorf("%d of %d deliveries keep their event (%v), want 0 of 5", kept, delivered, err)
	}
}

// An event that fails every attempt parks its stream: the later events of
// its key wait, other keys go on, and a replay sends them in order.
func TestParking(t *testing.T) {
	e := newEnv(t)
	endpoint := e.endpoint("/hook", false)
	other := e.endpoint("/other", false)
	e.start(0, 0) // three attempts

	a1, a2, a3, b1, b2 := e.event("a"), e.event("a"), e.event("a"), e.event("b"), e.event("b")
	e.mu.Lock()
	c1 := e.event("c") // a second stream that parks, and stays parked
	e.fail[a2.EventId], e.fail[c1.EventId] = true, true
	e.mu.Unlock()
	e.produce(e.public, a1, a2, a3, b1, b2, c1)

	parked := func() []Parked {
		p, err := e.queue.Parked(context.Background(), e.tenant)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Both endpoints fail on a2 and c1: each parks its own streams of a and c.
	e.eventually("the parked streams", func() bool { return len(parked()) == 4 })
	a4 := e.event("a")
	e.produce(e.public, a4)
	b3 := e.event("b")
	e.produce(e.public, b3)
	e.eventually("the events of the other key", func() bool { return slices.Contains(e.received("/hook"), b3.EventId) })

	want := []string{a1.EventId, a2.EventId, a2.EventId, a2.EventId}
	onA := func(path string) []string {
		return slices.DeleteFunc(e.received(path), func(s string) bool { return slices.Contains(ids(b1, b2, b3, c1), s) })
	}
	if got := onA("/hook"); !slices.Equal(got, want) {
		t.Errorf("the endpoint got %v of the parked key, want %v: three attempts and nothing after", got, want)
	}
	if got := slices.DeleteFunc(e.received("/hook"), func(s string) bool { return !slices.Contains(ids(b1, b2, b3), s) }); !slices.Equal(got, ids(b1, b2, b3)) {
		t.Errorf("the endpoint got %v of the other key, want %v", got, ids(b1, b2, b3))
	}
	var mine Parked
	for _, p := range parked() {
		if p.EndpointID == endpoint && p.StreamKey == "a" {
			mine = p
		}
	}
	if mine.StreamKey != "a" || mine.EventID.String() != a2.EventId || mine.Attempts != 3 || mine.Waiting != 2 || !strings.Contains(mine.LastError, "500") || mine.EventType != "account.blocked" {
		t.Errorf("the parked stream: %+v", mine)
	}

	// A replay of a stream that still fails: three attempts anew, parked again.
	if err := e.queue.Replay(context.Background(), e.clock, e.tenant, endpoint, "a"); err != nil {
		t.Fatal(err)
	}
	want = append(want, a2.EventId, a2.EventId, a2.EventId)
	e.eventually("the stream parked again", func() bool { return len(onA("/hook")) == len(want) && len(parked()) == 4 })
	time.Sleep(300 * time.Millisecond) // a fourth attempt would come now
	if got := onA("/hook"); !slices.Equal(got, want) {
		t.Errorf("after a replay that failed the endpoint got %v, want %v", got, want)
	}

	// The endpoint is repaired; the replay is of one endpoint's stream.
	e.mu.Lock()
	delete(e.fail, a2.EventId)
	e.mu.Unlock()
	if err := e.queue.Replay(context.Background(), e.clock, e.tenant, endpoint, "a"); err != nil {
		t.Fatal(err)
	}
	e.eventually("the replayed stream", func() bool { return slices.Contains(e.received("/hook"), a4.EventId) })
	if got, want := onA("/hook"), append(want, ids(a2, a3, a4)...); !slices.Equal(got, want) {
		t.Errorf("after the replay the endpoint got %v, want %v", got, want)
	}
	if p := parked(); len(p) != 3 || slices.ContainsFunc(p, func(p Parked) bool { return p.EndpointID == endpoint && p.StreamKey != "c" }) {
		t.Errorf("parked after the replay: %+v, want this endpoint's stream c and the other endpoint's two", p)
	}
	if got := onA("/other"); len(got) != 4 {
		t.Errorf("the endpoint that was not replayed got %v", got)
	}
	if err := e.queue.Replay(context.Background(), e.clock, e.tenant, endpoint, "no such key"); !errors.Is(err, ErrNotFound) {
		t.Errorf("replay of a stream with nothing owed: %v, want ErrNotFound", err)
	}

	// A disabled endpoint is owed nothing and gets nothing more.
	if err := e.queue.DisableEndpoint(context.Background(), e.tenant, other); err != nil {
		t.Fatal(err)
	}
	if err := e.queue.DisableEndpoint(context.Background(), e.tenant, other); !errors.Is(err, ErrNotFound) {
		t.Errorf("disable twice: %v, want ErrNotFound", err)
	}
	if p := parked(); len(p) != 1 || p[0].EndpointID != endpoint {
		t.Errorf("parked after the other endpoint was disabled: %+v, want this endpoint's stream c", p)
	}
	a5 := e.event("a")
	e.produce(e.public, a5)
	e.eventually("the event after the disabling", func() bool { return slices.Contains(e.received("/hook"), a5.EventId) })
	e.stop()
	if got := e.received("/other"); slices.Contains(got, a5.EventId) || slices.Contains(got, a3.EventId) {
		t.Errorf("the disabled endpoint got %v", got)
	}
	tx, err := e.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var owed int
	if _, err := tx.Exec(context.Background(), "SELECT set_config('cbs.tenant_id', $1, true)", e.tenant.String()); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(context.Background(), "SELECT count(*) FROM webhook_deliveries WHERE endpoint_id = $1 AND status <> 'delivered'", other).Scan(&owed); err != nil || owed != 0 {
		t.Errorf("the disabled endpoint is owed %d events (%v)", owed, err)
	}
}

// The service is stopped and started at random points while events arrive
// and the endpoint fails now and then: every event arrives, and a key's
// events are confirmed in the order of the topic.
func TestRestarts(t *testing.T) {
	e := newEnv(t)
	e.endpoint("/hook", false)
	var all []*eventsv1.Event
	failing := &flaky{}
	e.receiver.Config.Handler = failing.wrap(e.receiver.Config.Handler)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 120 {
			ev := e.event(fmt.Sprint("k", i%4))
			all = append(all, ev)
			e.produce(e.public, ev)
			time.Sleep(5 * time.Millisecond)
		}
	}()
	for running := true; running; {
		e.start(0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
		select {
		case <-done:
			running = false
		case <-time.After(time.Duration(50+rand.IntN(400)) * time.Millisecond):
			e.stop()
		}
	}
	failing.off()
	e.eventually("every event", func() bool {
		got := e.received("/hook")
		return !slices.ContainsFunc(all, func(ev *eventsv1.Event) bool { return !slices.Contains(got, ev.EventId) })
	})
	e.stop()

	// The confirmed attempts of a key are its events in order, each once
	// or, after a stop between the answer and its record, again.
	confirmed := map[string][]string{}
	key := map[string]string{}
	for _, ev := range all {
		key[ev.EventId] = ev.AggregateId
	}
	for _, eventID := range failing.confirmed() {
		k := key[eventID]
		if n := len(confirmed[k]); n == 0 || confirmed[k][n-1] != eventID {
			confirmed[k] = append(confirmed[k], eventID)
		}
	}
	for k, got := range confirmed {
		var want []string
		for _, ev := range all {
			if ev.AggregateId == k {
				want = append(want, ev.EventId)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("key %s was confirmed %d events in an order that is not the topic's (%d events)", k, len(got), len(want))
		}
	}
	if p, err := e.queue.Parked(context.Background(), e.tenant); err != nil || len(p) != 0 {
		t.Errorf("parked: %+v, %v", p, err)
	}
}

// flaky fails every third request before the receiver sees it, and records
// the ones it let through.
type flaky struct {
	mu   sync.Mutex
	n    int
	done bool
	ok   []string
}

func (f *flaky) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.n++
		fail := !f.done && f.n%3 == 0
		if !fail {
			f.ok = append(f.ok, r.Header.Get(HeaderID))
		}
		f.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (f *flaky) off() { f.mu.Lock(); f.done = true; f.mu.Unlock() }

func (f *flaky) confirmed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ok)
}

// Without the dev flag an endpoint is https at a public address, checked
// where the connection is made, and a redirect is an answer.
func TestTargets(t *testing.T) {
	for address, want := range map[string]bool{
		"93.184.215.14": true, "2606:2800:21f:cb07:6820:80da:af6b:8b2c": true,
		"127.0.0.1": false, "::1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "::": false, "fe80::1": false,
		"fd00::1": false, "::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false, "::ffff:100.64.0.1": false, "64:ff9b::7f00:1": false,
		"224.0.0.1": false, "255.255.255.255": false, "198.18.0.1": false,
	} {
		if got := public(netip.MustParseAddr(address)); got != want {
			t.Errorf("public(%s) = %t, want %t", address, got, want)
		}
	}
	for url, want := range map[string]bool{
		"https://example.com/hook": true, "http://example.com/hook": false, "ftp://example.com": false,
		"https://user:secret@example.com/": false, "https:///hook": false, "example.com/hook": false, "https://example.com/#x": false,
	} {
		if err := checkURL(url, false); (err == nil) != want {
			t.Errorf("checkURL(%s) = %v, want ok %t", url, err, want)
		}
	}
	if err := checkURL("http://localhost:8080/hook", true); err != nil {
		t.Errorf("with the dev flag: %v", err)
	}

	signer, _ := signing.NewKeySigner(bytes.Repeat([]byte{7}, 32))
	c := clock.NewTest(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	event, _ := proto.Marshal(&eventsv1.Event{EventId: "e"})
	reached := false
	local := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer local.Close()
	strict := newSender(c, time.Second, false)
	if err := strict.send(context.Background(), signer, local.URL, id.New(c), event); !errors.Is(err, ErrTarget) || reached {
		t.Errorf("an https endpoint on loopback: %v, reached %t; want ErrTarget before a connection", err, reached)
	}
	// A name that resolves to loopback is refused like the address.
	if err := strict.send(context.Background(), signer, "https://localhost:"+local.URL[strings.LastIndex(local.URL, ":")+1:], id.New(c), event); !errors.Is(err, ErrTarget) || reached {
		t.Errorf("an https endpoint at a name for loopback: %v, reached %t", err, reached)
	}

	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer target.Close()
	redirect := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusTemporaryRedirect))
	defer redirect.Close()
	dev := newSender(c, time.Second, true)
	if err := dev.send(context.Background(), signer, redirect.URL, id.New(c), event); err == nil || !strings.Contains(err.Error(), "307") || reached {
		t.Errorf("a redirect: %v, followed %t; want a failed attempt", err, reached)
	}
	if err := dev.send(context.Background(), signer, target.URL, id.New(c), event); err != nil || !reached {
		t.Errorf("with the dev flag: %v, reached %t", err, reached)
	}
}

func TestVerify(t *testing.T) {
	signer, _ := signing.NewKeySigner(bytes.Repeat([]byte{7}, 32))
	stranger, _ := signing.NewKeySigner(bytes.Repeat([]byte{8}, 32))
	c := clock.NewTest(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	var header http.Header
	var body []byte
	receiver := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		header, body = r.Header.Clone(), nil
		body, _ = io.ReadAll(r.Body)
	}))
	defer receiver.Close()
	event, _ := proto.Marshal(&eventsv1.Event{EventId: "e", Type: "account.blocked"})
	if err := newSender(c, time.Second, true).send(context.Background(), signer, receiver.URL, id.New(c), event); err != nil {
		t.Fatal(err)
	}
	if err := Verify(signer.Public(), header, body); err != nil {
		t.Fatal(err)
	}
	if err := Verify(stranger.Public(), header, body); err == nil {
		t.Error("verified with another key")
	}
	if err := Verify(signer.Public(), header, append(body, ' ')); err == nil {
		t.Error("verified a changed body")
	}
	for _, name := range []string{HeaderID, HeaderTimestamp} {
		changed := header.Clone()
		changed.Set(name, changed.Get(name)+"0")
		if err := Verify(signer.Public(), changed, body); err == nil {
			t.Errorf("verified a changed %s", name)
		}
	}
	unsigned := header.Clone()
	unsigned.Del(HeaderSignature)
	if err := Verify(signer.Public(), unsigned, body); err == nil {
		t.Error("verified without a signature")
	}
}

func TestParseSchedule(t *testing.T) {
	got, err := ParseSchedule("5s, 1m,10ms")
	if want := []time.Duration{5 * time.Second, time.Minute, 10 * time.Millisecond}; err != nil || !slices.Equal(got, want) {
		t.Errorf("a schedule: %v (%v), want %v", got, err, want)
	}
	for _, bad := range []string{"", "5s,", "0s", "-1s", "soon"} {
		if got, err := ParseSchedule(bad); err == nil {
			t.Errorf("%q: %v, want an error", bad, got)
		}
	}
}
