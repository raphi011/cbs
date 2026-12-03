// Command console-dev is `make run`: the Ledger, Core and the console
// against the Postgres from `make up`, with a new tenant, until interrupted.
package main

import (
	"cmp"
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
	// The console's URL should not change from run to run, so its port is
	// fixed; say so before the services start if it is taken.
	addr := cmp.Or(os.Getenv("CONSOLE_ADDR"), "127.0.0.1:8082")
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("the console's address is taken, set CONSOLE_ADDR to another: %w", err)
	}
	_ = l.Close()
	// Before the services start: an interrupt must reach Stop, not end this process.
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt, syscall.SIGTERM)

	stack, err := devstack.Start()
	if err != nil {
		return err
	}
	defer stack.Stop()
	devstack.Step("build the console binary")
	console, err := stack.Build("./console/cmd/console")
	if err != nil {
		return err
	}
	devstack.Step("console serve on " + addr)
	if err := stack.Serve(addr, console, "-addr", addr, "-core-url", "http://"+stack.CoreAddr, "-tenant", stack.TenantID); err != nil {
		return err
	}
	fmt.Printf("\nCore:    http://%s (header Cbs-Tenant: %s)\nConsole: http://%s\nCtrl-C stops all three.\n\n", stack.CoreAddr, stack.TenantID, addr)
	<-interrupt
	return nil
}
