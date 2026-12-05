package sandbox

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/raphi011/cbs/api/gen/cbs/gateway/v1"
	"github.com/raphi011/cbs/api/gen/cbs/gateway/v1/gatewayv1connect"
	"github.com/raphi011/cbs/devstack/traffic"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/signing"
	"github.com/raphi011/cbs/platform/tenant"
)

var ctx = context.Background()

// rail is the simulated rail as the page sees it: it records what it is
// sent, and says of every payment what status holds.
type rail struct {
	gatewayv1connect.UnimplementedSimRailServiceHandler
	mu      sync.Mutex
	got     []proto.Message
	tenants []string
	status  map[string]*gatewayv1.GetPaymentResponse
}

func (r *rail) record(m proto.Message, h http.Header) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got, r.tenants = append(r.got, m), append(r.tenants, h.Get(tenant.Header))
}

func (r *rail) Deliver(_ context.Context, req *connect.Request[gatewayv1.DeliverRequest]) (*connect.Response[gatewayv1.DeliverResponse], error) {
	r.record(req.Msg, req.Header())
	return connect.NewResponse(&gatewayv1.DeliverResponse{}), nil
}

func (r *rail) SendPayment(_ context.Context, req *connect.Request[gatewayv1.SendPaymentRequest]) (*connect.Response[gatewayv1.SendPaymentResponse], error) {
	r.record(req.Msg, req.Header())
	if req.Msg.Amount == "0" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("amount: must be greater than 0"))
	}
	return connect.NewResponse(&gatewayv1.SendPaymentResponse{}), nil
}

func (r *rail) GetPayment(_ context.Context, req *connect.Request[gatewayv1.GetPaymentRequest]) (*connect.Response[gatewayv1.GetPaymentResponse], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.status[req.Msg.Ref]; ok {
		return connect.NewResponse(p), nil
	}
	return nil, connect.NewError(connect.CodeNotFound, errors.New("no such payment"))
}

// The page turns its forms into the scheme's messages for the stack's
// tenant, lists what the rail says of the payments it sent with the answers
// that fit, stops and starts services, and runs a synthetic round.
func TestSandbox(t *testing.T) {
	r := &rail{status: map[string]*gatewayv1.GetPaymentResponse{}}
	mux := http.NewServeMux()
	mux.Handle(gatewayv1connect.NewSimRailServiceHandler(r))
	railServer := httptest.NewServer(mux)
	defer railServer.Close()
	var calls []string
	stoppable := Service{
		Name: "hooks", About: "fails by its policy",
		Stop: func() { calls = append(calls, "stop") }, Start: func() error { calls = append(calls, "start"); return nil },
	}
	signer, err := signing.NewKeySigner(make([]byte, ed25519.SeedSize))
	if err != nil {
		t.Fatal(err)
	}
	var admin [][]string
	parkedOut := ""
	handler, receiver, err := New(Config{
		TenantID: "tenant-1", SimRailURL: railServer.URL, Asset: "EUR", Scale: 2, ConsoleURL: "http://console.test", Services: []Service{stoppable}, Deny: []string{"Evil Corp"},
		Synthetic: func(account string) (string, error) {
			if account != "acc-1" {
				return "no such account", errors.New("exit status 1")
			}
			return "round 1 ok", nil
		},
		Customers:  []traffic.Customer{{Persona: traffic.Personas[1], Identifier: "AT-daily"}},
		EndpointID: "ep-1", KeyID: signer.KeyID(), PublicKey: signer.Public(), Clock: clock.NewTest(time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)),
		Admin: func(args ...string) (string, error) {
			admin = append(admin, args)
			if args[0] == "parked" {
				return parkedOut, nil
			}
			return "", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	page := httptest.NewServer(handler)
	defer page.Close()
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	send := func(path string, form url.Values) string {
		t.Helper()
		resp, err := browser.PostForm(page.URL+path, form)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || resp.Request.URL.Path != "/" {
			t.Fatalf("%s: status %d at %s", path, resp.StatusCode, resp.Request.URL.Path)
		}
		return string(body)
	}
	wantMessage := func(what string, want proto.Message) {
		t.Helper()
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.got) == 0 || !proto.Equal(r.got[len(r.got)-1], want) || r.tenants[len(r.tenants)-1] != "tenant-1" {
			t.Errorf("%s: the rail got %v for %v, want %v", what, r.got, r.tenants, want)
		}
	}

	got := send("/payments/in", url.Values{"ref": {" in-1 "}, "identifier": {"AT61"}, "amount": {"10.5"}, "counterparty_name": {"Evil Corp"}, "reference_text": {"inv 1"}})
	wantMessage("a payment in", &gatewayv1.DeliverRequest{Messages: []*gatewayv1.RailMessage{{Kind: &gatewayv1.RailMessage_PaymentIn{PaymentIn: &gatewayv1.PaymentIn{
		Ref: "in-1", Identifier: "AT61", Amount: "1050", CounterpartyName: "Evil Corp", ReferenceText: "inv 1",
	}}}}})
	if !strings.Contains(got, "The scheme delivered payment in-1.") || !strings.Contains(got, "rail says") {
		t.Errorf("the page after a payment in:\n%s", got)
	}
	send("/payments/out", url.Values{"ref": {"out-1"}, "identifier": {"AT61"}, "amount": {"3"}, "counterparty_name": {"Bob"}})
	wantMessage("a payment out", &gatewayv1.SendPaymentRequest{Ref: "out-1", Identifier: "AT61", Amount: "300", CounterpartyName: "Bob"})
	if got := send("/payments/out", url.Values{"ref": {"out-2"}, "amount": {"0"}}); !strings.Contains(got, `class="failed"`) || !strings.Contains(got, "amount: must be greater than 0") {
		t.Errorf("a payment out the rail refuses:\n%s", got)
	}

	// More decimal places than the asset has are refused, not rounded, and
	// nothing reaches the rail.
	for _, path := range []string{"/payments/in", "/payments/out"} {
		sentBefore := len(r.got)
		if got := send(path, url.Values{"ref": {"fine-1"}, "identifier": {"AT61"}, "amount": {"1.005"}}); len(r.got) != sentBefore ||
			!strings.Contains(got, `class="failed"`) || !strings.Contains(got, "amount: must be a number with at most 2 decimal places") || strings.Contains(got, ">fine-1<") {
			t.Errorf("%s with three decimal places sent %v:\n%s", path, r.got[sentBefore:], got)
		}
	}

	r.mu.Lock()
	r.status["in-1"] = &gatewayv1.GetPaymentResponse{Direction: "in", Status: "rejected", Reason: "screening_vetoed", Amount: "1050"}
	r.status["out-1"] = &gatewayv1.GetPaymentResponse{Direction: "out", Status: "held", Amount: "300", AccountId: "acc-1"}
	r.mu.Unlock()
	got = send("/settle", url.Values{"cycle": {"c-1"}})
	wantMessage("a settlement", &gatewayv1.DeliverRequest{Messages: []*gatewayv1.RailMessage{{Kind: &gatewayv1.RailMessage_Settle{Settle: &gatewayv1.Settle{Cycle: "c-1"}}}}})
	for _, want := range []string{
		"<td class=\"num\">10.50 EUR</td><td>rejected</td><td>screening_vetoed</td>", "<td class=\"num\">3.00 EUR</td>", `value="10.00"`, "Amount, in EUR", "deposits 0.01 EUR on an account", `href="http://console.test/accounts/acc-1"`, `action="/payments/out-1/accept"`, `action="/payments/out-1/reject"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the payments lack %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "out-1") > strings.Index(got, ">in-1<") || strings.Contains(got, "/payments/in-1/") || strings.Contains(got, ">out-2<") {
		t.Errorf("the payments are not newest first, a payment in has answers, or one the rail refused is listed:\n%s", got)
	}
	send("/payments/out-1/accept", url.Values{})
	wantMessage("an accept", &gatewayv1.DeliverRequest{Messages: []*gatewayv1.RailMessage{{Kind: &gatewayv1.RailMessage_Accept{Accept: &gatewayv1.PaymentAnswer{Ref: "out-1"}}}}})

	if got := send("/services/hooks/stop", url.Values{}); !strings.Contains(got, "hooks is stopped.") || !strings.Contains(got, "<strong>stopped</strong>") || !strings.Contains(got, `action="/services/hooks/start"`) {
		t.Errorf("the page after a stop:\n%s", got)
	}
	send("/services/hooks/stop", url.Values{})
	send("/services/hooks/start", url.Values{})
	if strings.Join(calls, ",") != "stop,start" {
		t.Errorf("the service was told %v, want stop then start", calls)
	}

	if got := send("/synthetic", url.Values{"account_id": {"acc-1"}}); !strings.Contains(got, "The round passed.") || !strings.Contains(got, "round 1 ok") {
		t.Errorf("a round that passes:\n%s", got)
	}
	if got := send("/synthetic", url.Values{"account_id": {"acc-2"}}); !strings.Contains(got, "The round failed: exit status 1") || !strings.Contains(got, "no such account") {
		t.Errorf("a round that fails:\n%s", got)
	}
	// The outcome is shown once.
	if resp, err := browser.Get(page.URL); err == nil {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if strings.Contains(string(body), "The round failed") {
			t.Errorf("the outcome is shown again:\n%s", body)
		}
	}
	// The receiver keeps what it gets and checks the signature; down, it
	// answers 503.
	endpoint := httptest.NewServer(receiver)
	defer endpoint.Close()
	deliver := func(body string, tamper bool) int {
		t.Helper()
		signature, _, err := signer.Sign(ctx, []byte("evt-1.1764842400."+body))
		if err != nil {
			t.Fatal(err)
		}
		if tamper {
			body += " "
		}
		req, _ := http.NewRequest(http.MethodPost, endpoint.URL, strings.NewReader(body))
		req.Header.Set("Webhook-Id", "evt-1")
		req.Header.Set("Webhook-Timestamp", "1764842400")
		req.Header.Set("Webhook-Key-Id", signer.KeyID())
		req.Header.Set("Webhook-Signature", "v1a,"+base64.StdEncoding.EncodeToString(signature))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if status := deliver(`{"type":"transaction.posted"}`, false); status != http.StatusNoContent {
		t.Errorf("a delivery: status %d", status)
	}
	send("/receiver/down", url.Values{})
	if status := deliver(`{"type":"account.opened"}`, true); status != http.StatusServiceUnavailable {
		t.Errorf("a delivery while down: status %d", status)
	}
	parkedOut = `endpoint=ep-1 stream=acc-ledger-1 event=evt-1 type=account.opened attempts=4 waiting=2 received=2026-12-04T10:00:00Z error="HTTP 503"` + "\n"
	got = send("/receiver/up", url.Values{})
	for _, want := range []string{
		"The receiver answers 204 again.",
		"<td>10:00:00</td><td class=\"num\">503</td><td>account.opened</td><td><strong>does not verify</strong></td>",
		"<td>10:00:00</td><td class=\"num\">204</td><td>transaction.posted</td><td>valid</td>",
		"<td class=\"id\">acc-ledger-1</td><td>account.opened</td><td class=\"num\">4</td><td class=\"num\">2</td><td>HTTP 503</td>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the webhooks lack %q:\n%s", want, got)
		}
	}
	if strings.Index(got, ">503<") > strings.Index(got, ">204<") {
		t.Errorf("the deliveries are not newest first:\n%s", got)
	}
	send("/parked/replay", url.Values{"endpoint_id": {"ep-1"}, "stream_key": {"acc-ledger-1"}})
	// The page that follows asks for the parked streams again.
	if replayed := admin[len(admin)-2]; strings.Join(replayed, " ") != "replay tenant-1 ep-1 acc-ledger-1" {
		t.Errorf("the replay asked gateway admin %v", replayed)
	}
	parkedOut = "something else\n"
	if got := send("/receiver/up", url.Values{}); !strings.Contains(got, "gateway admin parked printed a line it should not") {
		t.Errorf("a line of gateway admin parked the page cannot read:\n%s", got)
	}

	// The traffic: started with a seed, it sends that seed's payments of the
	// customers to the rail for the tenant until stopped.
	if got := send("/traffic/start", url.Values{"seed": {"x"}, "day_seconds": {"1"}}); !strings.Contains(got, "seed: must be a whole number") {
		t.Errorf("a seed that is no number:\n%s", got)
	}
	if got := send("/traffic/start", url.Values{"seed": {"5"}, "day_seconds": {"1"}}); !strings.Contains(got, "The traffic runs with seed 5.") ||
		!strings.Contains(got, "Running with seed 5") || !strings.Contains(got, "<td>AT-daily</td>") {
		t.Errorf("the traffic started:\n%s", got)
	}
	first := func() *gatewayv1.SendPaymentRequest {
		r.mu.Lock()
		defer r.mu.Unlock()
		for i, m := range r.got {
			if p, ok := m.(*gatewayv1.SendPaymentRequest); ok && strings.HasPrefix(p.Ref, "trf-5-") && r.tenants[i] == "tenant-1" {
				return p
			}
		}
		return nil
	}
	for deadline := time.Now().Add(10 * time.Second); first() == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the rail got no payment of the traffic")
		}
	}
	if p := first(); p.Identifier != "AT-daily" {
		t.Errorf("the traffic's payment: %v", p)
	}
	if got := send("/traffic/stop", url.Values{}); !strings.Contains(got, "The traffic is stopped.") || !strings.Contains(got, "Stopped. Seed 5") {
		t.Errorf("the traffic stopped:\n%s", got)
	}

	// A form of another site is refused.
	req, _ := http.NewRequest(http.MethodPost, page.URL+"/services/hooks/stop", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("a post from another site: %v %v", resp, err)
	}
}
