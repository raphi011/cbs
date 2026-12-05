// Package sandbox is the page of `make run` that plays the world outside the
// bank: the scheme of the simulated rail, and the stack's processes that a
// scenario stops and starts. What the bank makes of it is seen in the
// console, which has staff powers only; this page has none and is never part
// of a deployment.
package sandbox

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	mathrand "math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	gatewayv1 "github.com/raphi011/cbs/api/gen/cbs/gateway/v1"
	"github.com/raphi011/cbs/api/gen/cbs/gateway/v1/gatewayv1connect"
	"github.com/raphi011/cbs/devstack/traffic"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/money"
	"github.com/raphi011/cbs/platform/tenant"
)

// Service is a process of the stack that the page stops and starts.
type Service struct {
	Name  string
	About string // what a scenario shows with it stopped
	Stop  func()
	Start func() error
}

// Link is another page of the stack.
type Link struct{ Name, URL string }

type Config struct {
	TenantID   string
	SimRailURL string // base URL of gateway simrail
	// The rail's asset: its code, and the scale Core serves (C159).
	Asset      string
	Scale      int
	ConsoleURL string // base URL of the console, for links to its pages
	Links      []Link
	Services   []Service
	Deny       []string // the names the simulated screening vetoes
	// Synthetic runs one round of the synthetic-tenant check on an account
	// and returns what it printed.
	Synthetic func(accountID string) (string, error)

	// The tenant's webhook endpoint, which the receiver plays: the key that
	// signs deliveries, and gateway admin for the endpoint's parked streams.
	EndpointID string
	KeyID      string
	PublicKey  ed25519.PublicKey
	Admin      func(args ...string) (string, error)
	Clock      clock.Clock

	// Customers are the accounts the traffic pays in and out of; none, and
	// the page starts no traffic.
	Customers []traffic.Customer
}

type sandbox struct {
	cfg     Config
	rail    gatewayv1connect.SimRailServiceClient
	traffic *traffic.Runner

	// One action at a time: the services' Stop and Start are not safe to
	// call at once.
	mu      sync.Mutex
	stopped map[string]bool
	refs    []string // of the payments sent from the page, oldest first
	// shortcut: one outcome for every browser, shown to whichever loads the
	// page next; enough for one developer at a time.
	outcome outcome

	// The receiver's, apart: a delivery must not wait for a synthetic round.
	recvMu     sync.Mutex
	down       bool
	deliveries []delivery // the newest maxDeliveries, oldest first
}

type outcome struct {
	Text   string
	Failed bool
	Output string // of a synthetic round
}

// New returns the page's handler and the receiver's, which is the tenant's
// webhook endpoint.
func New(cfg Config) (page, receiver http.Handler, err error) {
	if cfg.TenantID == "" || cfg.SimRailURL == "" || cfg.Asset == "" || cfg.Scale < 0 || cfg.ConsoleURL == "" || cfg.Synthetic == nil ||
		cfg.EndpointID == "" || cfg.KeyID == "" || len(cfg.PublicKey) != ed25519.PublicKeySize || cfg.Admin == nil || cfg.Clock == nil {
		return nil, nil, errors.New("sandbox: tenant, rail URL, asset, console URL, synthetic round, endpoint, signing key, admin and clock must all be configured")
	}
	withTenant := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set(tenant.Header, cfg.TenantID)
			return next(ctx, req)
		}
	})
	s := &sandbox{
		cfg:     cfg,
		rail:    gatewayv1connect.NewSimRailServiceClient(http.DefaultClient, cfg.SimRailURL, connect.WithInterceptors(withTenant)),
		stopped: map[string]bool{},
	}
	s.traffic = traffic.NewRunner(s.rail, cfg.Customers)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.show)
	mux.HandleFunc("POST /payments/in", s.action(s.paymentIn))
	mux.HandleFunc("POST /payments/out", s.action(s.paymentOut))
	mux.HandleFunc("POST /payments/{ref}/{answer}", s.action(s.answer))
	mux.HandleFunc("POST /settle", s.action(s.settle))
	mux.HandleFunc("POST /services/{name}/{do}", s.action(s.service))
	mux.HandleFunc("POST /synthetic", s.action(s.synthetic))
	mux.HandleFunc("POST /receiver/{state}", s.action(s.receiverState))
	mux.HandleFunc("POST /parked/replay", s.action(s.replay))
	mux.HandleFunc("POST /traffic/{do}", s.action(s.trafficDo))
	// A page of another site must not post a form here.
	return http.NewCrossOriginProtection().Handler(mux), http.HandlerFunc(s.receive), nil
}

func newRef() string { return "sbx-" + strings.ToLower(rand.Text()[:10]) }

// action runs a form's action, keeps its outcome for the next page, and
// sends the browser back to the page.
func (s *sandbox) action(do func(r *http.Request) (outcome, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		o, err := do(r)
		if err != nil {
			o = outcome{Text: err.Error(), Failed: true, Output: o.Output}
		}
		s.outcome = o
		s.mu.Unlock()
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

func field(r *http.Request, name string) string { return strings.TrimSpace(r.PostFormValue(name)) }

// sent remembers a payment the page sent, for the list.
func (s *sandbox) sent(ref string) {
	if !slices.Contains(s.refs, ref) {
		s.refs = append(s.refs, ref)
	}
}

func (s *sandbox) deliver(ctx context.Context, m *gatewayv1.RailMessage) error {
	_, err := s.rail.Deliver(ctx, connect.NewRequest(&gatewayv1.DeliverRequest{Messages: []*gatewayv1.RailMessage{m}}))
	return err
}

// amount is how the page shows an amount of the rail (C164): a plain decimal
// and the asset's code.
func (c Config) amount(units string) string {
	a, err := money.Parse(units)
	if err != nil {
		return units
	}
	return a.Format(c.Scale) + " " + c.Asset
}

// units is the amount for the rail of a decimal typed into a form. More
// decimal places than the asset has are refused, not rounded.
func (c Config) units(typed string) (string, error) {
	a, err := money.ParseDecimal(typed, c.Scale)
	if err != nil {
		return "", fmt.Errorf("amount: must be a number with at most %d decimal places", c.Scale)
	}
	return a.String(), nil
}

func (s *sandbox) paymentIn(r *http.Request) (outcome, error) {
	ref := field(r, "ref")
	amount, err := s.cfg.units(field(r, "amount"))
	if err != nil {
		return outcome{}, err
	}
	err = s.deliver(r.Context(), &gatewayv1.RailMessage{Kind: &gatewayv1.RailMessage_PaymentIn{PaymentIn: &gatewayv1.PaymentIn{
		Ref: ref, Identifier: field(r, "identifier"), Amount: amount,
		CounterpartyName: field(r, "counterparty_name"), ReferenceText: field(r, "reference_text"),
	}}})
	if err != nil {
		return outcome{}, err
	}
	s.sent(ref)
	return outcome{Text: "The scheme delivered payment " + ref + "."}, nil
}

func (s *sandbox) paymentOut(r *http.Request) (outcome, error) {
	ref := field(r, "ref")
	amount, err := s.cfg.units(field(r, "amount"))
	if err != nil {
		return outcome{}, err
	}
	resp, err := s.rail.SendPayment(r.Context(), connect.NewRequest(&gatewayv1.SendPaymentRequest{
		Ref: ref, Identifier: field(r, "identifier"), Amount: amount,
		CounterpartyName: field(r, "counterparty_name"), ReferenceText: field(r, "reference_text"),
	}))
	if err != nil {
		return outcome{}, err
	}
	s.sent(ref)
	if resp.Msg.Duplicate {
		return outcome{Text: "The rail had payment " + ref + " already."}, nil
	}
	return outcome{Text: "The customer sent payment " + ref + "."}, nil
}

// answer is the scheme's answer to a payment out.
func (s *sandbox) answer(r *http.Request) (outcome, error) {
	ref := r.PathValue("ref")
	a := &gatewayv1.PaymentAnswer{Ref: ref}
	m := &gatewayv1.RailMessage{}
	switch r.PathValue("answer") {
	case "accept":
		m.Kind = &gatewayv1.RailMessage_Accept{Accept: a}
	case "reject":
		m.Kind = &gatewayv1.RailMessage_Reject{Reject: a}
	case "return":
		m.Kind = &gatewayv1.RailMessage_Return{Return: a}
	default:
		return outcome{}, errors.New("no such answer: " + r.PathValue("answer"))
	}
	if err := s.deliver(r.Context(), m); err != nil {
		return outcome{}, err
	}
	return outcome{Text: "The scheme answered " + r.PathValue("answer") + " to payment " + ref + "."}, nil
}

func (s *sandbox) settle(r *http.Request) (outcome, error) {
	cycle := field(r, "cycle")
	if err := s.deliver(r.Context(), &gatewayv1.RailMessage{Kind: &gatewayv1.RailMessage_Settle{Settle: &gatewayv1.Settle{Cycle: cycle}}}); err != nil {
		return outcome{}, err
	}
	return outcome{Text: "The scheme settled cycle " + cycle + "."}, nil
}

func (s *sandbox) service(r *http.Request) (outcome, error) {
	name := r.PathValue("name")
	i := slices.IndexFunc(s.cfg.Services, func(v Service) bool { return v.Name == name })
	if i < 0 {
		return outcome{}, errors.New("no such service: " + name)
	}
	v := s.cfg.Services[i]
	switch do := r.PathValue("do"); {
	case do == "stop" && !s.stopped[name]:
		v.Stop()
		s.stopped[name] = true
		return outcome{Text: name + " is stopped."}, nil
	case do == "start" && s.stopped[name]:
		if err := v.Start(); err != nil {
			return outcome{}, err
		}
		s.stopped[name] = false
		return outcome{Text: name + " runs again."}, nil
	}
	return outcome{Text: "Nothing to do: " + name + " is as asked."}, nil
}

func (s *sandbox) synthetic(r *http.Request) (outcome, error) {
	out, err := s.cfg.Synthetic(field(r, "account_id"))
	if err != nil {
		return outcome{Output: out}, errors.New("The round failed: " + err.Error())
	}
	return outcome{Text: "The round passed.", Output: out}, nil
}

// trafficDo starts the customers' traffic, with a seed of its own if the
// form names none, or stops it.
func (s *sandbox) trafficDo(r *http.Request) (outcome, error) {
	if r.PathValue("do") != "start" {
		s.traffic.Stop()
		return outcome{Text: "The traffic is stopped."}, nil
	}
	seed := mathrand.Uint64()
	if typed := field(r, "seed"); typed != "" {
		var err error
		if seed, err = strconv.ParseUint(typed, 10, 64); err != nil {
			return outcome{}, errors.New("seed: must be a whole number, or empty")
		}
	}
	seconds, err := strconv.Atoi(field(r, "day_seconds"))
	if err != nil || seconds < 1 || seconds > 86400 {
		return outcome{}, errors.New("a simulated day takes 1 to 86400 seconds")
	}
	if err := s.traffic.Start(seed, time.Duration(seconds)*time.Second); err != nil {
		return outcome{}, err
	}
	return outcome{Text: "The traffic runs with seed " + strconv.FormatUint(seed, 10) + "."}, nil
}

// payment is a row of the list: what the rail says of a payment.
type payment struct {
	Ref string
	*gatewayv1.GetPaymentResponse
	Err string // the rail could not say
}

func (s *sandbox) show(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	o, refs := s.outcome, slices.Clone(s.refs)
	s.outcome = outcome{}
	running := map[string]bool{}
	for _, v := range s.cfg.Services {
		running[v.Name] = !s.stopped[v.Name]
	}
	s.mu.Unlock()
	s.recvMu.Lock()
	down, deliveries := s.down, slices.Clone(s.deliveries)
	s.recvMu.Unlock()
	slices.Reverse(deliveries)
	parked, parkedErr := s.parked()
	var payments []payment
	for _, ref := range slices.Backward(refs) {
		p := payment{Ref: ref, GetPaymentResponse: &gatewayv1.GetPaymentResponse{}}
		resp, err := s.rail.GetPayment(r.Context(), connect.NewRequest(&gatewayv1.GetPaymentRequest{Ref: ref}))
		if err != nil {
			p.Err = err.Error()
		} else {
			p.GetPaymentResponse = resp.Msg
		}
		payments = append(payments, p)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := page(s.cfg, running, o, payments, webhooksView{Down: down, Deliveries: deliveries, Parked: parked, ParkedErr: parkedErr}, s.traffic.Status()).Render(r.Context(), w); err != nil {
		slog.ErrorContext(r.Context(), "sandbox: render", "error", err)
	}
}
