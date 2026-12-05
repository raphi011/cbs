package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	gatewayv1 "github.com/raphi011/cbs/api/gen/cbs/gateway/v1"
	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/gateway/gatewaytest"
	"github.com/raphi011/cbs/gateway/internal/webhooks"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/signing"
	"github.com/raphi011/cbs/platform/tenant"
	"github.com/raphi011/cbs/platform/testdb"
)

var ctx = context.Background()

const service = "/cbs.gateway.v1.WebhookService/"

// env is a Gateway database, the edge on a test server, two tenants, and
// the tokens of Dex's two machine clients: channel acts for tenant, other
// for the other tenant, once they have a credential.
type env struct {
	t                    *testing.T
	database             string
	app, owner           *pgxpool.Pool
	queue                *webhooks.Queue
	url                  string
	tenant, otherTenant  id.ID
	channel, channelSub  string
	other, otherSub      string
	staff                string // a member of staff's token of the same issuer
	notAToken            string
	underAnotherScheme   string
	withAnotherSignature string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, tenant: id.New(clock.System{}), otherTenant: id.New(clock.System{})}
	e.database = gatewaytest.New(t)
	e.app = testdb.Pool(t, gatewaytest.DSN(e.database, "gateway_app"))
	e.owner = testdb.Pool(t, gatewaytest.DSN(e.database, "gateway_owner"))
	var err error
	wrapper, err := signing.NewWrapper(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if e.queue, err = webhooks.Open(e.app, wrapper); err != nil {
		t.Fatal(err)
	}
	authenticator, err := NewAuthenticator(ctx, devstack.Issuer, e.app)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(New(e.queue, clock.System{}, false).Handler(authenticator.Authenticate))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	e.url = server.URL

	if e.channel, e.channelSub, err = devstack.ClientToken(devstack.ChannelID, devstack.ChannelSecret); err != nil {
		t.Fatal(err)
	}
	if e.other, e.otherSub, err = devstack.ClientToken(devstack.OtherChannelID, devstack.OtherChannelSecret); err != nil {
		t.Fatal(err)
	}
	if e.staff, _, err = devstack.Token(devstack.Maker); err != nil {
		t.Fatal(err)
	}
	// The channel's token with another signature: one character changed, not
	// the last, whose low bits are padding.
	at := len(e.channel) - 10
	e.withAnotherSignature = "Bearer " + e.channel[:at] + map[bool]string{true: "A", false: "B"}[e.channel[at] != 'A'] + e.channel[at+1:]
	e.notAToken, e.underAnotherScheme = "Bearer not.a.token", "Basic "+e.channel
	e.channel, e.other, e.staff = "Bearer "+e.channel, "Bearer "+e.other, "Bearer "+e.staff
	return e
}

// credential makes the subject's credential what is given.
func (e *env) credential(subject string, tenantID id.ID, scopes ...string) {
	e.t.Helper()
	if _, err := e.owner.Exec(ctx, "DELETE FROM credentials WHERE subject = $1", subject); err != nil {
		e.t.Fatal(err)
	}
	if err := AddCredential(ctx, e.owner, subject, tenantID, scopes); err != nil {
		e.t.Fatal(err)
	}
}

// call posts a request as JSON and returns the HTTP status and the answer.
func (e *env) call(operation, authorization, request string) (int, string) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.url+service+operation, strings.NewReader(request))
	req.Header.Set("Content-Type", "application/json")
	// The header the Ledger once trusted names no tenant here.
	req.Header.Set(tenant.Header, e.tenant.String())
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// in runs fn in a transaction of the tenant, as gateway_app.
func (e *env) in(tenantID id.ID, fn func(tx pgx.Tx) error) {
	e.t.Helper()
	router := tenant.Router{Default: e.app}
	if err := router.InTx(tenant.With(ctx, tenantID), fn); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) text(tenantID id.ID, sql string, args ...any) (out string) {
	e.t.Helper()
	e.in(tenantID, func(tx pgx.Tx) error { return tx.QueryRow(ctx, sql, args...).Scan(&out) })
	return out
}

// parked gives the tenant an endpoint with a parked stream, and returns the
// endpoint and the stream's key.
func (e *env) parked(tenantID id.ID) (endpoint id.ID, key string) {
	e.t.Helper()
	added, err := e.queue.AddEndpoint(ctx, clock.System{}, tenantID, "https://hooks.example.com/"+tenantID.String(), false, false)
	endpoint = added.ID
	if err != nil {
		e.t.Fatal(err)
	}
	key = id.New(clock.System{}).String()
	e.in(tenantID, func(tx pgx.Tx) error {
		// The event that failed, and one that waits behind it.
		for _, status := range []string{"parked", "pending"} {
			if _, err := tx.Exec(ctx, `INSERT INTO webhook_deliveries (tenant_id, endpoint_id, event_id, stream_key, event_type, event, status, attempts, last_error)
				VALUES ($1, $2, $3, $4, 'account.opened', '\x00', $5, CASE $5 WHEN 'parked' THEN 10 ELSE 0 END, CASE $5 WHEN 'parked' THEN 'HTTP 500' END)`,
				tenantID, endpoint, id.New(clock.System{}), key, status); err != nil {
				return err
			}
		}
		return nil
	})
	return endpoint, key
}

// The authorisation matrix: every operation of WebhookService, called with
// every set of scopes, a revoked credential, a subject without one, another
// tenant's credential, and callers without a token the edge accepts. A call
// that is refused changes nothing and shows nothing; another tenant's
// credential neither sees nor changes this tenant's endpoints and streams.
func TestAuthorisation(t *testing.T) {
	e := newEnv(t)

	// What a call is about: a fresh endpoint of the tenant with a parked
	// stream. A read that is allowed shows `shows`; a write that is allowed
	// makes `changed` true.
	type subject struct {
		request string
		shows   string
		changed func() bool
	}
	endpoints := func() string {
		return e.text(e.tenant, "SELECT count(*)::text FROM webhook_endpoints WHERE tenant_id = $1", e.tenant)
	}
	operations := map[string]func() subject{
		"AddEndpoint": func() subject {
			before := endpoints()
			return subject{request: `{"url": "https://hooks.example.com/new"}`, changed: func() bool { return endpoints() != before }}
		},
		"AddEndpoint, restricted": func() subject {
			before := endpoints()
			return subject{request: `{"url": "https://hooks.example.com/new", "restricted": true}`, changed: func() bool { return endpoints() != before }}
		},
		"ListEndpoints": func() subject {
			endpoint, _ := e.parked(e.tenant)
			return subject{request: `{}`, shows: endpoint.String()}
		},
		"DisableEndpoint": func() subject {
			endpoint, _ := e.parked(e.tenant)
			return subject{request: `{"endpointId": "` + endpoint.String() + `"}`, changed: func() bool {
				return e.text(e.tenant, "SELECT status FROM webhook_endpoints WHERE tenant_id = $1 AND endpoint_id = $2", e.tenant, endpoint) != "active"
			}}
		},
		"ListParked": func() subject {
			_, key := e.parked(e.tenant)
			return subject{request: `{}`, shows: key}
		},
		"Replay": func() subject {
			endpoint, key := e.parked(e.tenant)
			return subject{request: `{"endpointId": "` + endpoint.String() + `", "streamKey": "` + key + `"}`, changed: func() bool {
				return e.text(e.tenant, "SELECT count(*)::text FROM webhook_deliveries WHERE tenant_id = $1 AND stream_key = $2 AND status = 'parked'", e.tenant, key) != "1"
			}}
		},
	}
	names := []string{"AddEndpoint", "AddEndpoint, restricted", "ListEndpoints", "DisableEndpoint", "ListParked", "Replay"}
	methods := gatewayv1.File_cbs_gateway_v1_gateway_proto.Services().ByName("WebhookService").Methods()
	if methods.Len() != len(names)-1 || methods.Len() != len(needs) {
		t.Fatalf("WebhookService has %d operations, the matrix %d and the scope table %d", methods.Len(), len(names)-1, len(needs))
	}
	for i := range methods.Len() {
		if name := string(methods.Get(i).Name()); operations[name] == nil {
			t.Errorf("%s is not in the matrix", name)
		}
	}

	reads := []string{"ListEndpoints", "ListParked"}
	writes := []string{"AddEndpoint", "DisableEndpoint", "Replay"}
	none := []string{}
	callers := []struct {
		name          string
		prepare       func()
		authorization string
		refused       int      // the status of what is not in may
		may           []string // answered 200, on this tenant
	}{
		{"webhooks:read", func() { e.credential(e.channelSub, e.tenant, ScopeRead) }, e.channel, 403, reads},
		{"webhooks:write", func() { e.credential(e.channelSub, e.tenant, ScopeWrite) }, e.channel, 403, writes},
		{"webhooks:restricted", func() { e.credential(e.channelSub, e.tenant, ScopeRestricted) }, e.channel, 403, none},
		{"webhooks:read and webhooks:restricted", func() { e.credential(e.channelSub, e.tenant, ScopeRead, ScopeRestricted) }, e.channel, 403, reads},
		{"webhooks:write and webhooks:restricted", func() { e.credential(e.channelSub, e.tenant, ScopeWrite, ScopeRestricted) }, e.channel, 403,
			append([]string{"AddEndpoint, restricted"}, writes...)},
		{"webhooks:read and webhooks:write", func() { e.credential(e.channelSub, e.tenant, ScopeRead, ScopeWrite) }, e.channel, 403, append(slices.Clone(reads), writes...)},
		{"every scope", func() { e.credential(e.channelSub, e.tenant, Scopes...) }, e.channel, 403, names},
		{"a credential without a scope", func() { e.credential(e.channelSub, e.tenant) }, e.channel, 403, none},
		{"a revoked credential with every scope", func() {
			e.credential(e.channelSub, e.tenant, Scopes...)
			if err := Revoke(ctx, e.owner, e.channelSub); err != nil {
				t.Fatal(err)
			}
		}, e.channel, 403, none},
		{"a client without a credential", func() {
			if _, err := e.owner.Exec(ctx, "DELETE FROM credentials WHERE subject = $1", e.channelSub); err != nil {
				t.Fatal(err)
			}
		}, e.channel, 403, none},
		// From here on the channel has every scope: none of these callers is it.
		{"a member of staff", func() { e.credential(e.channelSub, e.tenant, Scopes...) }, e.staff, 403, none},
		{"no token", nil, "", 401, none},
		{"a token with another signature", nil, e.withAnotherSignature, 401, none},
		{"something that is not a token", nil, e.notAToken, 401, none},
		{"the token under another scheme", nil, e.underAnotherScheme, 401, none},
	}
	for _, c := range callers {
		if c.prepare != nil {
			c.prepare()
		}
		for _, name := range names {
			s := operations[name]()
			want := c.refused
			if slices.Contains(c.may, name) {
				want = http.StatusOK
			}
			got, body := e.call(strings.TrimSuffix(name, ", restricted"), c.authorization, s.request)
			if got != want {
				t.Errorf("%s by %s: HTTP %d, want %d (%s)", name, c.name, got, want, body)
			}
			if s.changed != nil && s.changed() != (want == http.StatusOK) {
				t.Errorf("%s by %s: changed is %t", name, c.name, s.changed())
			}
			if s.shows != "" && strings.Contains(body, s.shows) != (want == http.StatusOK) {
				t.Errorf("%s by %s: shown is %t: %s", name, c.name, strings.Contains(body, s.shows), body)
			}
		}
	}

	// Another tenant's credential with every scope, against what is this
	// tenant's: it is answered, about its own tenant.
	e.credential(e.otherSub, e.otherTenant, Scopes...)
	for name, want := range map[string]int{
		"AddEndpoint": 200, "AddEndpoint, restricted": 200, "ListEndpoints": 200, "DisableEndpoint": 404, "ListParked": 200, "Replay": 404,
	} {
		s := operations[name]()
		got, body := e.call(strings.TrimSuffix(name, ", restricted"), e.other, s.request)
		if got != want {
			t.Errorf("%s by another tenant's credential: HTTP %d, want %d (%s)", name, got, want, body)
		}
		if s.changed != nil && s.changed() {
			t.Errorf("%s by another tenant's credential changed this tenant", name)
		}
		if s.shows != "" && strings.Contains(body, s.shows) {
			t.Errorf("%s by another tenant's credential shows this tenant: %s", name, body)
		}
	}
	// Its two endpoints are its own tenant's, and it is shown its own.
	theirs, err := e.queue.Endpoints(ctx, e.otherTenant)
	if err != nil || len(theirs) != 2 || theirs[0].Restricted == theirs[1].Restricted {
		t.Fatalf("the other tenant's endpoints: %v, %v", theirs, err)
	}
	endpoint, key := e.parked(e.otherTenant)
	if _, body := e.call("ListEndpoints", e.other, `{}`); !strings.Contains(body, theirs[0].ID.String()) || !strings.Contains(body, theirs[1].ID.String()) {
		t.Errorf("the other tenant's own endpoints: %s", body)
	}
	var list gatewayv1.ListParkedResponse
	_, body := e.call("ListParked", e.other, `{}`)
	if err := protojson.Unmarshal([]byte(body), &list); err != nil || len(list.Parked) != 1 {
		t.Fatalf("the other tenant's own parked streams: %s (%v)", body, err)
	}
	if p := list.Parked[0]; p.EndpointId != endpoint.String() || p.StreamKey != key || p.EventType != "account.opened" || p.Attempts != 10 ||
		p.LastError != "HTTP 500" || p.Waiting != 1 || p.EventId == "" || time.Since(p.ReceivedAt.AsTime()).Abs() > time.Minute {
		t.Errorf("the other tenant's own parked stream: %v", p)
	}
	// And the channel, with every scope, does not reach the other tenant.
	if got, _ := e.call("DisableEndpoint", e.channel, `{"endpointId": "`+endpoint.String()+`"}`); got != 404 {
		t.Errorf("the other tenant's endpoint disabled by this one: HTTP %d", got)
	}
	if got, _ := e.call("Replay", e.channel, `{"endpointId": "`+endpoint.String()+`", "streamKey": "`+key+`"}`); got != 404 {
		t.Errorf("the other tenant's stream replayed by this one: HTTP %d", got)
	}
}

// What the edge answers a caller that may call, about a request that is
// wrong.
func TestRequests(t *testing.T) {
	e := newEnv(t)
	e.credential(e.channelSub, e.tenant, Scopes...)
	endpoint, key := e.parked(e.tenant)
	unknown := id.New(clock.System{}).String()
	for name, c := range map[string]struct {
		operation, request string
		want               int
	}{
		"an endpoint over http":                     {"AddEndpoint", `{"url": "http://hooks.example.com/"}`, 400},
		"an endpoint with a user":                   {"AddEndpoint", `{"url": "https://user@hooks.example.com/"}`, 400},
		"no URL":                                    {"AddEndpoint", `{}`, 400},
		"an endpoint id that is none":               {"DisableEndpoint", `{"endpointId": "x"}`, 400},
		"an endpoint that does not exist":           {"DisableEndpoint", `{"endpointId": "` + unknown + `"}`, 404},
		"a replay with an endpoint id that is none": {"Replay", `{"endpointId": "", "streamKey": "` + key + `"}`, 400},
		"a replay of a stream that does not wait":   {"Replay", `{"endpointId": "` + endpoint.String() + `", "streamKey": "other"}`, 404},
		"an operation there is not":                 {"DropEverything", `{}`, 403},
		// Ignored, as any field the contract does not have.
		"a tenant in the request": {"ListEndpoints", `{"tenantId": "` + e.otherTenant.String() + `"}`, 200},
	} {
		if got, body := e.call(c.operation, e.channel, c.request); got != c.want {
			t.Errorf("%s: HTTP %d, want %d (%s)", name, got, c.want, body)
		}
	}
	// A replay starts the stream again and is answered once.
	request := `{"endpointId": "` + endpoint.String() + `", "streamKey": "` + key + `"}`
	if got, body := e.call("Replay", e.channel, request); got != 200 {
		t.Fatalf("replay: HTTP %d (%s)", got, body)
	}
	if jobs := e.text(e.tenant, "SELECT count(*)::text FROM river_job WHERE kind = 'webhook_deliver' AND args->>'endpoint_id' = $1", endpoint.String()); jobs != "1" {
		t.Errorf("a replay left %s jobs", jobs)
	}
	// A disabled endpoint is disabled once.
	disable := `{"endpointId": "` + endpoint.String() + `"}`
	if got, _ := e.call("DisableEndpoint", e.channel, disable); got != 200 {
		t.Fatalf("disable: HTTP %d", got)
	}
	if got, _ := e.call("DisableEndpoint", e.channel, disable); got != 404 {
		t.Errorf("disable twice: HTTP %d", got)
	}
	if _, body := e.call("ListEndpoints", e.channel, `{}`); !strings.Contains(strings.ReplaceAll(body, " ", ""), `"disabled":true`) {
		t.Errorf("the disabled endpoint: %s", body)
	}
}

// Credentials are the owner's to write, and a subject has one for good.
func TestCredentials(t *testing.T) {
	e := newEnv(t)
	for name, scopes := range map[string][]string{
		"an unknown scope": {ScopeRead, "webhooks:all"}, "a scope twice": {ScopeRead, ScopeRead}, "an empty scope": {""},
	} {
		if err := AddCredential(ctx, e.owner, "s", e.tenant, scopes); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := AddCredential(ctx, e.owner, "", e.tenant, nil); err == nil {
		t.Error("a credential without a subject was accepted")
	}
	if err := AddCredential(ctx, e.owner, "s", id.ID{}, nil); err == nil {
		t.Error("a credential without a tenant was accepted")
	}
	// The database knows the scopes too.
	if _, err := e.owner.Exec(ctx, "INSERT INTO credentials (subject, tenant_id, scopes) VALUES ('s', $1, '{webhooks:all}')", e.tenant); err == nil {
		t.Error("the table took an unknown scope")
	}

	if err := AddCredential(ctx, e.owner, "one", e.tenant, []string{ScopeRead}); err != nil {
		t.Fatal(err)
	}
	if err := AddCredential(ctx, e.owner, "two", e.tenant, []string{ScopeWrite, ScopeRestricted}); err != nil {
		t.Fatal(err)
	}
	if err := AddCredential(ctx, e.owner, "theirs", e.otherTenant, Scopes); err != nil {
		t.Fatal(err)
	}
	if err := AddCredential(ctx, e.owner, "one", e.otherTenant, Scopes); err == nil {
		t.Error("a subject got a second credential")
	}
	if err := Revoke(ctx, e.owner, "one"); err != nil {
		t.Fatal(err)
	}
	if err := Revoke(ctx, e.owner, "one"); !errors.Is(err, ErrNoCredential) {
		t.Errorf("revoked twice: %v", err)
	}
	if err := Revoke(ctx, e.owner, "nobody"); !errors.Is(err, ErrNoCredential) {
		t.Errorf("revoked a subject without a credential: %v", err)
	}
	if err := AddCredential(ctx, e.owner, "one", e.tenant, Scopes); err == nil {
		t.Error("a revoked subject got a credential again")
	}
	got, err := Credentials(ctx, e.owner, e.tenant)
	if err != nil || len(got) != 2 || got[0].Subject != "one" || got[0].RevokedAt == nil || !slices.Equal(got[0].Scopes, []string{ScopeRead}) ||
		got[1].Subject != "two" || got[1].RevokedAt != nil || !slices.Equal(got[1].Scopes, []string{ScopeWrite, ScopeRestricted}) || got[1].TenantID != e.tenant {
		t.Errorf("the tenant's credentials: %+v, %v", got, err)
	}

	// The service's role reads them and changes none, with or without a tenant.
	for _, statement := range []string{
		"INSERT INTO credentials (subject, tenant_id, scopes) VALUES ('mine', gen_random_uuid(), '{webhooks:write}')",
		"UPDATE credentials SET scopes = '{webhooks:read,webhooks:write,webhooks:restricted}'",
		"UPDATE credentials SET revoked_at = NULL",
		"DELETE FROM credentials",
		"TRUNCATE credentials",
	} {
		if _, err := e.app.Exec(ctx, statement); err == nil {
			t.Errorf("gateway_app ran %q", statement)
		}
		router := tenant.Router{Default: e.app}
		_ = router.InTx(tenant.With(ctx, e.tenant), func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, statement); err == nil {
				t.Errorf("gateway_app ran %q in a tenant", statement)
			}
			return errors.New("roll back") // whatever it did
		})
	}
}

// The binary's server: loopback only, the same answers, a bound on the
// request, and an end when its context ends.
func TestRun(t *testing.T) {
	e := newEnv(t)
	for _, addr := range []string{":8083", "0.0.0.0:8083", "192.0.2.1:8083", "nowhere"} {
		if err := Run(ctx, e.app, Config{Addr: addr, Issuer: devstack.Issuer, Clock: clock.System{}}); err == nil || !strings.Contains(err.Error(), "listen address") {
			t.Errorf("served on %q: %v", addr, err)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	running, cancel := context.WithCancel(ctx)
	ended := make(chan error, 1)
	go func() {
		wrapper, _ := signing.NewWrapper(bytes.Repeat([]byte{7}, 32))
		ended <- Run(running, e.app, Config{Addr: addr, Issuer: devstack.Issuer, Clock: clock.System{}, AllowPrivate: true, Wrapper: wrapper})
	}()
	e.url = "http://" + addr
	e.credential(e.channelSub, e.tenant, Scopes...)
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
			break
		}
		select {
		case err := <-ended:
			t.Fatalf("the edge ended: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the edge does not listen")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// With the dev flag an endpoint may be http.
	// The answer has the endpoint's own key, and the list has it again.
	got, added := e.call("AddEndpoint", e.channel, `{"url": "http://localhost:9000/hook"}`)
	var key struct{ KeyID, PublicKey string }
	if err := json.Unmarshal([]byte(added), &key); got != 200 || err != nil || key.KeyID == "" || len(key.PublicKey) != 44 {
		t.Errorf("AddEndpoint: HTTP %d (%s), want a key id and a public key of 32 bytes", got, added)
	}
	if _, listed := e.call("ListEndpoints", e.channel, `{}`); !strings.Contains(listed, `"publicKey":"`+key.PublicKey+`"`) {
		t.Errorf("ListEndpoints: %s, want the key %s", listed, key.PublicKey)
	}
	if got, _ := e.call("ListEndpoints", "", `{}`); got != 401 {
		t.Errorf("ListEndpoints without a token: HTTP %d", got)
	}
	if got, body := e.call("AddEndpoint", e.channel, `{"url": "https://hooks.example.com/`+strings.Repeat("a", maxRequest)+`"}`); got != 429 {
		t.Errorf("a request over the bound: HTTP %d (%.100s)", got, body)
	}
	cancel()
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("the edge ended with %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the edge did not end")
	}
}
