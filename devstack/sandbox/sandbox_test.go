package sandbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/raphi011/cbs/api/gen/cbs/gateway/v1"
	"github.com/raphi011/cbs/api/gen/cbs/gateway/v1/gatewayv1connect"
	"github.com/raphi011/cbs/platform/tenant"
)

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
	handler, err := New(Config{
		TenantID: "tenant-1", SimRailURL: railServer.URL, ConsoleURL: "http://console.test", Services: []Service{stoppable}, Deny: []string{"Evil Corp"},
		Synthetic: func(account string) (string, error) {
			if account != "acc-1" {
				return "no such account", errors.New("exit status 1")
			}
			return "round 1 ok", nil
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

	got := send("/payments/in", url.Values{"ref": {" in-1 "}, "identifier": {"AT61"}, "amount": {"1000"}, "counterparty_name": {"Evil Corp"}, "reference_text": {"inv 1"}})
	wantMessage("a payment in", &gatewayv1.DeliverRequest{Messages: []*gatewayv1.RailMessage{{Kind: &gatewayv1.RailMessage_PaymentIn{PaymentIn: &gatewayv1.PaymentIn{
		Ref: "in-1", Identifier: "AT61", Amount: "1000", CounterpartyName: "Evil Corp", ReferenceText: "inv 1",
	}}}}})
	if !strings.Contains(got, "The scheme delivered payment in-1.") || !strings.Contains(got, "rail says") {
		t.Errorf("the page after a payment in:\n%s", got)
	}
	send("/payments/out", url.Values{"ref": {"out-1"}, "identifier": {"AT61"}, "amount": {"300"}, "counterparty_name": {"Bob"}})
	wantMessage("a payment out", &gatewayv1.SendPaymentRequest{Ref: "out-1", Identifier: "AT61", Amount: "300", CounterpartyName: "Bob"})
	if got := send("/payments/out", url.Values{"ref": {"out-2"}, "amount": {"0"}}); !strings.Contains(got, `class="failed"`) || !strings.Contains(got, "amount: must be greater than 0") {
		t.Errorf("a payment out the rail refuses:\n%s", got)
	}

	r.mu.Lock()
	r.status["in-1"] = &gatewayv1.GetPaymentResponse{Direction: "in", Status: "rejected", Reason: "screening_vetoed", Amount: "1000"}
	r.status["out-1"] = &gatewayv1.GetPaymentResponse{Direction: "out", Status: "held", Amount: "300", AccountId: "acc-1"}
	r.mu.Unlock()
	got = send("/settle", url.Values{"cycle": {"c-1"}})
	wantMessage("a settlement", &gatewayv1.DeliverRequest{Messages: []*gatewayv1.RailMessage{{Kind: &gatewayv1.RailMessage_Settle{Settle: &gatewayv1.Settle{Cycle: "c-1"}}}}})
	for _, want := range []string{
		"<td>rejected</td><td>screening_vetoed</td>", `href="http://console.test/accounts/acc-1"`, `action="/payments/out-1/accept"`, `action="/payments/out-1/reject"`,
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
	// A form of another site is refused.
	req, _ := http.NewRequest(http.MethodPost, page.URL+"/services/hooks/stop", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("a post from another site: %v %v", resp, err)
	}
}
