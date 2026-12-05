// Command console-dev is `make run`: the Ledger, Core with the hook host,
// the relay, the simulated rail, the webhook sender and the console against
// the Postgres from `make up`, with a new tenant, and the sandbox page that
// plays the world outside the bank, until interrupted.
//
// With -smoke it is `make smoke`, CI's test of the binaries as processes:
// the same stack takes some days of the customers' traffic and a synthetic
// round, and the run fails unless every payment ended where it can end, the
// Ledger's invariants hold and no service logged an error.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect"

	gatewayv1 "github.com/raphi011/cbs/api/gen/cbs/gateway/v1"
	"github.com/raphi011/cbs/api/gen/cbs/gateway/v1/gatewayv1connect"
	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/devstack/sandbox"
	"github.com/raphi011/cbs/devstack/traffic"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/tenant"
)

// Where the sandbox page listens, and its receiver: the tenant's webhook
// endpoint.
const (
	sandboxAddr  = "127.0.0.1:8089"
	receiverAddr = "127.0.0.1:8090"
)

func main() {
	smoke := flag.Bool("smoke", false, "run the traffic, check what it left, and exit")
	flag.Parse()
	if err := run(*smoke); err != nil {
		fmt.Fprintln(os.Stderr, "run: FAILED:", err)
		os.Exit(1)
	}
	if *smoke {
		fmt.Println("smoke: ok")
	}
}

func run(smoke bool) error {
	// Dex sends the browser back to this one address after a sign-in; say
	// so before the services start if it is taken. The sandbox's too.
	const addr = devstack.ConsoleAddr
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("the console's address is taken (another `make run`?): %w", err)
	}
	_ = l.Close()
	sandboxListener, err := net.Listen("tcp", sandboxAddr)
	if err != nil {
		return fmt.Errorf("the sandbox's address is taken (another `make run`?): %w", err)
	}
	defer func() { _ = sandboxListener.Close() }()
	receiverListener, err := net.Listen("tcp", receiverAddr)
	if err != nil {
		return fmt.Errorf("the sandbox receiver's address is taken (another `make run`?): %w", err)
	}
	defer func() { _ = receiverListener.Close() }()
	// Before the services start: an interrupt must reach Stop, not end this process.
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt, syscall.SIGTERM)

	maker, checker := devstack.Maker, devstack.Checker
	if smoke {
		maker, checker = devstack.Demo, devstack.DemoChecker
	}
	logs := &errorLines{to: os.Stderr}
	stack, err := devstack.Start(map[string]string{maker: "maker", checker: "checker"}, logs)
	if err != nil {
		return err
	}
	defer stack.Stop()
	devstack.Step("gateway relay to the broker; the topics are on http://localhost:8085")
	if err := stack.Relay(); err != nil {
		return err
	}
	devstack.Step("gateway simrail on " + devstack.SimRailAddr + ": the simulated rail")
	if err := stack.SimRail(); err != nil {
		return err
	}
	devstack.Step("gateway hooks on " + devstack.HooksAddr + ": the simulated screening, denying " + strings.Join(devstack.ScreeningDeny, ", "))
	if err := stack.Hooks(); err != nil {
		return err
	}
	devstack.Step("gateway webhooks, and the tenant's endpoint at the sandbox's receiver on " + receiverAddr)
	if err := stack.Webhooks(); err != nil {
		return err
	}
	endpointID, keyID, webhookKey, err := stack.AddEndpoint("http://" + receiverAddr + "/")
	if err != nil {
		return err
	}
	devstack.Step("gateway edge on " + devstack.EdgeAddr + ": the webhook operations and the docs for integrators")
	channelTenant, err := stack.Edge()
	if err != nil {
		return err
	}
	publicKey, err := base64.StdEncoding.DecodeString(webhookKey)
	if err != nil {
		return fmt.Errorf("gateway admin add-endpoint printed the key %q: %w", webhookKey, err)
	}

	devstack.Step("build the console binary")
	console, err := stack.Build("./console/cmd/console")
	if err != nil {
		return err
	}
	devstack.Step("console serve on " + addr)
	if err := stack.Serve(addr, console, "-addr", addr, "-core-url", "http://"+stack.CoreAddr, "-oidc-issuer", devstack.Issuer); err != nil {
		return err
	}

	scale, err := stack.AssetScale(devstack.SimRailAsset)
	if err != nil {
		return err
	}
	devstack.Step("open the accounts of the traffic's customers")
	customers, accountID, err := openCustomers(stack, maker, checker)
	if err != nil {
		return err
	}
	devstack.Step("a hook policy for " + devstack.FraudTypes + ": the fraud scorer is asked about every payment out")
	if err := fraudPolicy(stack, maker, checker); err != nil {
		return err
	}
	page, receiver, err := sandbox.New(sandbox.Config{
		TenantID: stack.TenantID, SimRailURL: "http://" + devstack.SimRailAddr, Asset: devstack.SimRailAsset, Scale: scale, ConsoleURL: "http://" + addr,
		Links: []sandbox.Link{
			{Name: "events (Redpanda Console)", URL: "http://localhost:8085"}, {Name: "databases (pgweb)", URL: "http://localhost:8086"},
			{Name: "docs for integrators", URL: "http://" + devstack.EdgeAddr + "/docs/"},
		},
		Services: []sandbox.Service{
			{Name: "ledger", About: "Core's commands get stuck intents, which the console's operations page repairs once it runs again.", Stop: stack.StopLedger, Start: stack.StartLedger},
			{Name: "hooks", About: "A type code with a hook fails by its policy: fail-closed rejects with screening_unavailable, fail-open books.", Stop: stack.StopHooks, Start: stack.StartHooks},
		},
		Deny: devstack.ScreeningDeny,
		Synthetic: func(accountID string) (string, error) {
			return syntheticRound(stack, accountID)
		},
		EndpointID: endpointID, KeyID: keyID, PublicKey: publicKey, Clock: clock.System{},
		Customers: customers,
		Admin:     func(args ...string) (string, error) { return stack.Gateway(append([]string{"admin"}, args...)...) },
	})
	if err != nil {
		return err
	}
	defer serve(page, sandboxListener)()
	defer serve(receiver, receiverListener)()
	if smoke {
		return smokeRun(stack, customers, accountID, logs)
	}

	fmt.Printf("\nConsole: http://%s\n         sign in as %s or %s, password %q\n", addr, devstack.Maker, devstack.Checker, devstack.Password)
	fmt.Printf("Sandbox: http://%s\n         payments on the simulated rail, webhook deliveries, services stopped and started, a synthetic round, the customers' traffic\n", sandboxAddr)
	fmt.Printf("Docs:    http://%s/docs/\n         the API reference and the integrators' guides\n", devstack.EdgeAddr)
	fmt.Printf("Core API: http://%s\n         as the users of the console; the edge's webhook operations (http://%s) as the client %s, secret %q\n",
		stack.CoreAddr, devstack.EdgeAddr, devstack.ChannelID, devstack.ChannelSecret)
	if channelTenant != stack.TenantID {
		fmt.Printf("         %s works for the tenant of an earlier run, %s: `make down && make up` gives it this run's\n", devstack.ChannelID, channelTenant)
	}
	fmt.Println("Ctrl-C stops them all.")
	<-interrupt
	return nil
}

// openCustomers onboards each customer of the traffic's population through
// the onboarding system, which opens the account without a checker. A
// persona with an overdraft gets its limit from staff: the maker asks, the
// checker approves. It returns the first account's id too, for a synthetic
// round.
func openCustomers(stack *devstack.Stack, makerEmail, checkerEmail string) (customers []traffic.Customer, accountID string, err error) {
	if !slices.Contains(devstack.ScreeningDeny, traffic.Sanctioned) {
		return nil, "", fmt.Errorf("the screening does not deny %q, the name the traffic expects it to", traffic.Sanctioned)
	}
	maker, _, err := devstack.Token(makerEmail)
	if err != nil {
		return nil, "", err
	}
	checker, _, err := devstack.Token(checkerEmail)
	if err != nil {
		return nil, "", err
	}
	for _, p := range traffic.Personas {
		for n := range p.Count {
			name := fmt.Sprintf("traffic-%s-%d", p.Name, n+1)
			account, iban, err := stack.Onboard(name, p.Legal, name)
			if err != nil {
				return nil, "", fmt.Errorf("%s: %w", name, err)
			}
			if accountID == "" {
				accountID = account
			}
			if p.OverdraftLimit > 0 {
				meta := func(step string) map[string]any {
					return map[string]any{"idempotencyKey": name + "-" + step, "issuedAt": time.Now().UTC().Format(time.RFC3339Nano)}
				}
				asked, err := devstack.Call(stack.CoreAddr, maker, "SetOverdraftLimit", map[string]any{"meta": meta("limit"), "accountId": account, "limit": fmt.Sprint(p.OverdraftLimit)})
				if err != nil {
					return nil, "", fmt.Errorf("%s: %w", name, err)
				}
				if _, err := devstack.Call(stack.CoreAddr, checker, "Approve", map[string]any{"meta": meta("limit-approve"), "approvalId": asked["approvalId"]}); err != nil {
					return nil, "", fmt.Errorf("%s: approve the limit: %w", name, err)
				}
			}
			customers = append(customers, traffic.Customer{Persona: p, Identifier: iban})
		}
	}
	return customers, accountID, nil
}

// fraudPolicy gives the rail's payment out a hook, so that the fraud scorer
// is asked: the maker sets the policy, the checker approves. Fail-open: a
// scorer that is down stops no payment.
func fraudPolicy(stack *devstack.Stack, makerEmail, checkerEmail string) error {
	maker, _, err := devstack.Token(makerEmail)
	if err != nil {
		return err
	}
	checker, _, err := devstack.Token(checkerEmail)
	if err != nil {
		return err
	}
	meta := func(step string) map[string]any {
		return map[string]any{"idempotencyKey": "fraud-policy-" + step, "issuedAt": time.Now().UTC().Format(time.RFC3339Nano)}
	}
	asked, err := devstack.Call(stack.CoreAddr, maker, "SetHookPolicy", map[string]any{
		"meta": meta("set"), "typeCode": devstack.FraudTypes, "mode": "HOOK_MODE_FAIL_OPEN", "timeoutMs": 2000,
	})
	if err != nil {
		return err
	}
	if _, err := devstack.Call(stack.CoreAddr, checker, "Approve", map[string]any{"meta": meta("approve"), "approvalId": asked["approvalId"]}); err != nil {
		return fmt.Errorf("approve the hook policy: %w", err)
	}
	return nil
}

// errorLines passes the services' logs on and counts the errors in them.
type errorLines struct {
	to    io.Writer
	mu    sync.Mutex
	n     int
	first string
}

// Write counts by chunk: slog writes a line at once, and a line cut in two
// by the pipe would be missed.
func (e *errorLines) Write(p []byte) (int, error) {
	e.mu.Lock()
	for line := range bytes.Lines(p) {
		if bytes.Contains(line, []byte(`"level":"ERROR"`)) {
			if e.n++; e.first == "" {
				e.first = string(bytes.TrimSpace(line))
			}
		}
	}
	e.mu.Unlock()
	return e.to.Write(p)
}

// The traffic of a smoke run. The seed is fixed, so every run sends the
// same payments: among them a return that follows its accept at once.
const (
	smokeSeed = 42
	smokeDays = 6
	smokeDay  = 2 * time.Second
)

// Where a payment can end, by the scheme's last word on it: anything else
// after the traffic is a payment that is stuck, failed, or not what the
// scheme was told. A payment out that found no funds is refused whatever
// the scheme says; a return that was worked before its accept releases.
var smokeEnds = map[traffic.Kind][]string{
	traffic.PayIn:  {"posted", "rejected", "suspense"},
	traffic.Accept: {"captured", "refused"},
	traffic.Reject: {"released", "refused"},
	traffic.Return: {"returned", "released", "refused"},
}

// smokeRun sends the traffic of the first days, then checks what it left.
func smokeRun(stack *devstack.Stack, customers []traffic.Customer, accountID string, logs *errorLines) error {
	ctx, cancel := context.WithTimeout(context.Background(), smokeDays*smokeDay+2*time.Minute)
	defer cancel()
	rail := gatewayv1connect.NewSimRailServiceClient(http.DefaultClient, "http://"+devstack.SimRailAddr,
		connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				req.Header().Set(tenant.Header, stack.TenantID)
				return next(ctx, req)
			}
		})))

	devstack.Step(fmt.Sprintf("smoke: %d days of traffic with seed %d, %v a day", smokeDays, smokeSeed, smokeDay))
	runner := traffic.NewRunner(rail, customers)
	if err := runner.Start(smokeSeed, smokeDay); err != nil {
		return err
	}
	for runner.Status().Day < smokeDays && ctx.Err() == nil {
		time.Sleep(50 * time.Millisecond)
	}
	runner.Stop()
	if s := runner.Status(); s.Day < smokeDays || s.Failed > 0 {
		return fmt.Errorf("the traffic got to day %d, the rail did not take %d: %s", s.Day, s.Failed, s.LastError)
	}

	devstack.Step("smoke: every payment ended where it can end")
	last := map[string]traffic.Kind{} // by reference: the scheme's last word
	for day := range smokeDays {
		for _, a := range traffic.Actions(smokeSeed, customers, day) {
			if a.Kind != traffic.PayOut && a.Kind != traffic.Settle {
				last[a.Ref] = a.Kind // the day is in order, and a return follows its accept
			}
		}
	}
	ended := map[string]int{}
	for ref, word := range last {
		for {
			resp, err := rail.GetPayment(ctx, connect.NewRequest(&gatewayv1.GetPaymentRequest{Ref: ref}))
			if err != nil {
				return fmt.Errorf("payment %s: %w", ref, err)
			}
			p := resp.Msg
			if slices.Contains(smokeEnds[word], p.Status) {
				ended[string(word)+" "+p.Status]++
				break
			}
			if p.Status == "failed" || ctx.Err() != nil {
				return fmt.Errorf("payment %s is %s after the scheme's %s: %s", ref, p.Status, word, p.Reason)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	fmt.Println("  ", ended)
	// The run means something only if money moved each way and came back.
	for _, want := range []string{"pay_in posted", "accept captured", "reject released"} {
		if ended[want] == 0 {
			return fmt.Errorf("no payment ended as %q: %v", want, ended)
		}
	}
	if ended["return returned"]+ended["return released"] == 0 {
		return fmt.Errorf("no payment was returned: %v", ended)
	}

	devstack.Step("smoke: a round of the synthetic-tenant check, from a posting to its signed webhook")
	if out, err := syntheticRound(stack, accountID); err != nil {
		return fmt.Errorf("the synthetic round: %w\n%s", err, out)
	}
	devstack.Step("smoke: ledger admin check-invariants")
	if err := stack.CheckLedger(); err != nil {
		return fmt.Errorf("the Ledger's invariants: %w", err)
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	if logs.n > 0 {
		return fmt.Errorf("the services logged %d errors, the first: %s", logs.n, logs.first)
	}
	return nil
}

// serve serves a handler until the returned func shuts it down.
func serve(handler http.Handler, l net.Listener) (shutdown func()) {
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- server.Serve(l) }()
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, "sandbox:", err)
		}
	}
}

// syntheticRound runs one round with an endpoint at the check's address for
// the round alone: one left behind would fail, park, and hold back the
// events of the next round's account.
func syntheticRound(stack *devstack.Stack, accountID string) (string, error) {
	endpointID, _, webhookKey, err := stack.AddEndpoint("http://" + devstack.SyntheticAddr + "/")
	if err != nil {
		return "", fmt.Errorf("add the check's endpoint: %w", err)
	}
	out, err := stack.Synthetic(accountID, webhookKey, 1)
	if _, disableErr := stack.Gateway("admin", "disable-endpoint", stack.TenantID, endpointID); disableErr != nil {
		err = errors.Join(err, fmt.Errorf("disable the check's endpoint: %w", disableErr))
	}
	return out, err
}
