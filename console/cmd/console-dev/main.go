// Command console-dev is `make run`: the Ledger, Core, the relay and the
// console against the Postgres from `make up`, with a new tenant, until interrupted.
package main

import (
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/raphi011/cbs/devstack"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "run: FAILED:", err)
		os.Exit(1)
	}
}

func run() error {
	// Dex sends the browser back to this one address after a sign-in; say
	// so before the services start if it is taken.
	const addr = devstack.ConsoleAddr
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("the console's address is taken (another `make run`?): %w", err)
	}
	_ = l.Close()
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
	devstack.Step("build the console binary")
	console, err := stack.Build("./console/cmd/console")
	if err != nil {
		return err
	}
	devstack.Step("console serve on " + addr)
	if err := stack.Serve(addr, console, "-addr", addr, "-core-url", "http://"+stack.CoreAddr, "-oidc-issuer", devstack.Issuer); err != nil {
		return err
	}
	fmt.Printf("\nConsole: http://%s\n         sign in as %s or %s, password %q\nCtrl-C stops all four.\n\n", addr, devstack.Maker, devstack.Checker, devstack.Password)
	<-interrupt
	return nil
}
