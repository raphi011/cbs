// Command console-dev is `make run`: the Ledger, Core with the hook host,
// the relay, the simulated rail, the webhook sender and the console against
// the Postgres from `make up`, with a new tenant, and the sandbox page that
// plays the world outside the bank, until interrupted.
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/devstack/sandbox"
	"github.com/raphi011/cbs/platform/clock"
)

// Where the sandbox page listens, and its receiver: the tenant's webhook
// endpoint.
const (
	sandboxAddr  = "127.0.0.1:8089"
	receiverAddr = "127.0.0.1:8090"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "run: FAILED:", err)
		os.Exit(1)
	}
}

func run() error {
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

	stack, err := devstack.Start(map[string]string{devstack.Maker: "maker", devstack.Checker: "checker"})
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
	endpointID, err := stack.Gateway("admin", "add-endpoint", "-allow-private-endpoints", stack.TenantID, "http://"+receiverAddr+"/")
	if err != nil {
		return err
	}
	printed, err := stack.Gateway("admin", "public-key")
	if err != nil {
		return err
	}
	keyID, webhookKey, _ := strings.Cut(printed, " ")
	publicKey, err := base64.StdEncoding.DecodeString(webhookKey)
	if err != nil {
		return fmt.Errorf("gateway admin public-key printed %q: %w", printed, err)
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
	page, receiver, err := sandbox.New(sandbox.Config{
		TenantID: stack.TenantID, SimRailURL: "http://" + devstack.SimRailAddr, Asset: devstack.SimRailAsset, Scale: scale, ConsoleURL: "http://" + addr,
		Links: []sandbox.Link{{Name: "events (Redpanda Console)", URL: "http://localhost:8085"}, {Name: "databases (pgweb)", URL: "http://localhost:8086"}},
		Services: []sandbox.Service{
			{Name: "ledger", About: "Core's commands get stuck intents, which the console's operations page repairs once it runs again.", Stop: stack.StopLedger, Start: stack.StartLedger},
			{Name: "hooks", About: "A type code with a hook fails by its policy: fail-closed rejects with screening_unavailable, fail-open books.", Stop: stack.StopHooks, Start: stack.StartHooks},
		},
		Deny: devstack.ScreeningDeny,
		Synthetic: func(accountID string) (string, error) {
			return syntheticRound(stack, accountID, webhookKey)
		},
		EndpointID: endpointID, KeyID: keyID, PublicKey: publicKey, Clock: clock.System{},
		Admin: func(args ...string) (string, error) { return stack.Gateway(append([]string{"admin"}, args...)...) },
	})
	if err != nil {
		return err
	}
	defer serve(page, sandboxListener)()
	defer serve(receiver, receiverListener)()

	fmt.Printf("\nConsole: http://%s\n         sign in as %s or %s, password %q\n", addr, devstack.Maker, devstack.Checker, devstack.Password)
	fmt.Printf("Sandbox: http://%s\n         payments on the simulated rail, webhook deliveries, services stopped and started, a synthetic round\n", sandboxAddr)
	fmt.Println("Ctrl-C stops them all.")
	<-interrupt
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
func syntheticRound(stack *devstack.Stack, accountID, webhookKey string) (string, error) {
	endpointID, err := stack.Gateway("admin", "add-endpoint", "-allow-private-endpoints", stack.TenantID, "http://"+devstack.SyntheticAddr+"/")
	if err != nil {
		return "", fmt.Errorf("add the check's endpoint: %w", err)
	}
	out, err := stack.Synthetic(accountID, webhookKey, 1)
	if _, disableErr := stack.Gateway("admin", "disable-endpoint", stack.TenantID, endpointID); disableErr != nil {
		err = errors.Join(err, fmt.Errorf("disable the check's endpoint: %w", disableErr))
	}
	return out, err
}
