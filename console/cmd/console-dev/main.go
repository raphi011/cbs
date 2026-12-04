// Command console-dev is `make run`: the Ledger, Core with the hook host,
// the relay, the simulated rail, the webhook sender and the console against
// the Postgres from `make up`, with a new tenant, and the sandbox page that
// plays the world outside the bank, until interrupted.
package main

import (
	"context"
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
)

// SandboxAddr is where the sandbox page listens.
const sandboxAddr = "127.0.0.1:8089"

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
	devstack.Step("gateway webhooks, and an endpoint of the tenant at " + devstack.SyntheticAddr + " for the synthetic round")
	if err := stack.Webhooks(); err != nil {
		return err
	}
	if _, err := stack.Gateway("admin", "add-endpoint", "-allow-private-endpoints", stack.TenantID, "http://"+devstack.SyntheticAddr+"/"); err != nil {
		return err
	}
	printed, err := stack.Gateway("admin", "public-key")
	if err != nil {
		return err
	}
	_, webhookKey, _ := strings.Cut(printed, " ")

	devstack.Step("build the console binary")
	console, err := stack.Build("./console/cmd/console")
	if err != nil {
		return err
	}
	devstack.Step("console serve on " + addr)
	if err := stack.Serve(addr, console, "-addr", addr, "-core-url", "http://"+stack.CoreAddr, "-oidc-issuer", devstack.Issuer); err != nil {
		return err
	}

	handler, err := sandbox.New(sandbox.Config{
		TenantID: stack.TenantID, SimRailURL: "http://" + devstack.SimRailAddr, ConsoleURL: "http://" + addr,
		Links: []sandbox.Link{{Name: "events (Redpanda Console)", URL: "http://localhost:8085"}, {Name: "databases (pgweb)", URL: "http://localhost:8086"}},
		Services: []sandbox.Service{
			{Name: "ledger", About: "Core's commands get stuck intents, which the console's operations page repairs once it runs again.", Stop: stack.StopLedger, Start: stack.StartLedger},
			{Name: "hooks", About: "A type code with a hook fails by its policy: fail-closed rejects with screening_unavailable, fail-open books.", Stop: stack.StopHooks, Start: stack.StartHooks},
		},
		Deny:      devstack.ScreeningDeny,
		Synthetic: func(accountID string) (string, error) { return stack.Synthetic(accountID, webhookKey, 1) },
	})
	if err != nil {
		return err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- server.Serve(sandboxListener) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, "sandbox:", err)
		}
	}()

	fmt.Printf("\nConsole: http://%s\n         sign in as %s or %s, password %q\n", addr, devstack.Maker, devstack.Checker, devstack.Password)
	fmt.Printf("Sandbox: http://%s\n         payments on the simulated rail, services stopped and started, a synthetic round\n", sandboxAddr)
	fmt.Println("Ctrl-C stops them all.")
	<-interrupt
	return nil
}
