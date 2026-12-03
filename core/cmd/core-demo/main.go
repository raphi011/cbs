// Command core-demo is `make demo-core`: it builds and starts the Ledger and
// Core against the Postgres from `make up`, then over HTTP/JSON opens a
// current account and posts to it. It exits non-zero when a step does not
// give the expected result.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "demo-core: FAILED:", err)
		os.Exit(1)
	}
	fmt.Println("demo-core: ok")
}

func step(what string) { fmt.Println("== " + what) }

func randomHex() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// freeAddr takes a port and gives it back, for a server started next.
func freeAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String(), nil
}

func run() (err error) {
	dir, err := os.MkdirTemp("", "core-demo")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	keyFile := filepath.Join(dir, "root.key")
	if err := os.WriteFile(keyFile, []byte(randomHex()), 0o600); err != nil {
		return err
	}
	ledgerAddr, err := freeAddr()
	if err != nil {
		return err
	}
	coreAddr, err := freeAddr()
	if err != nil {
		return err
	}

	// The dev roles of compose/initdb, unless the environment says otherwise.
	env := os.Environ()
	for name, dsn := range map[string]string{
		"LEDGER_OWNER_DSN": "ledger_owner@cbs_ledger", "LEDGER_APP_DSN": "ledger_app@cbs_ledger",
		"CORE_OWNER_DSN": "core_owner@cbs_core", "CORE_APP_DSN": "core_app@cbs_core",
	} {
		if os.Getenv(name) == "" {
			role, database, _ := strings.Cut(dsn, "@")
			env = append(env, fmt.Sprintf("%s=postgres://%[2]s:%[2]s@localhost:54329/%s?sslmode=disable", name, role, database))
		}
	}
	env = append(env, "LEDGER_FIELD_KEYS=demo:"+randomHex(), "CORE_LEDGER_URL=http://"+ledgerAddr)
	command := func(name string, args ...string) *exec.Cmd {
		c := exec.Command(name, args...)
		c.Env, c.Stderr = env, os.Stderr
		return c
	}
	// serve starts a service and waits until it listens. stop ends it.
	serve := func(addr string, c *exec.Cmd) (stop func(), err error) {
		if err := c.Start(); err != nil {
			return nil, err
		}
		exited := make(chan error, 1)
		go func() { exited <- c.Wait() }()
		stop = func() {
			_ = c.Process.Signal(syscall.SIGTERM)
			if err := <-exited; err != nil {
				fmt.Fprintf(os.Stderr, "%s did not stop cleanly: %v\n", c.Args[0], err)
			}
		}
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if conn, err := net.Dial("tcp", addr); err == nil {
				_ = conn.Close()
				return stop, nil
			}
			if time.Now().After(deadline) {
				stop()
				return nil, fmt.Errorf("%s did not start listening", c.Args[0])
			}
		}
	}

	step("build the ledger and core binaries")
	ledger, core := filepath.Join(dir, "ledger"), filepath.Join(dir, "core")
	for binary, pkg := range map[string]string{ledger: "./ledger/cmd/ledger", core: "./core/cmd/core"} {
		if err := command("go", "build", "-o", binary, pkg).Run(); err != nil {
			return err
		}
	}
	step("ledger maintain, core maintain (migrations, as the owner roles)")
	if err := command(ledger, "maintain").Run(); err != nil {
		return fmt.Errorf("ledger maintain (is the Postgres from `make up` running?): %w", err)
	}
	if err := command(core, "maintain").Run(); err != nil {
		return fmt.Errorf("core maintain (a Postgres volume from before Core existed lacks its roles: `make down && make up`): %w", err)
	}
	step("ledger admin create-tenant")
	out, err := command(ledger, "admin", "create-tenant").Output()
	if err != nil {
		return err
	}
	tenantID := strings.TrimSpace(string(out))
	fmt.Println("   tenant", tenantID)

	step("ledger serve on " + ledgerAddr)
	stop, err := serve(ledgerAddr, command(ledger, "serve", "-addr", ledgerAddr, "-root-key-file", keyFile, "-root-dir", filepath.Join(dir, "roots")))
	if err != nil {
		return err
	}
	defer stop()
	step("core admin bootstrap-tenant (calendar, EUR, entity, cash clearing, product, posting rules)")
	if err := command(core, "admin", "bootstrap-tenant", tenantID).Run(); err != nil {
		return err
	}
	step("core serve on " + coreAddr)
	stop, err = serve(coreAddr, command(core, "serve", "-addr", coreAddr))
	if err != nil {
		return err
	}
	defer stop()

	// call sends one request as JSON and returns the response's fields.
	keys := 0
	call := func(method string, request map[string]any, command bool) (map[string]any, error) {
		if command {
			keys++
			request["meta"] = map[string]any{"idempotencyKey": fmt.Sprintf("demo-%d", keys), "actor": "demo"}
		}
		body, _ := json.Marshal(request)
		req, _ := http.NewRequest(http.MethodPost, "http://"+coreAddr+"/cbs.core.v1.CoreService/"+method, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Cbs-Tenant", tenantID)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		text, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		fmt.Printf("-> %s %s\n   %s\n", method, body, text)
		var fields map[string]any
		if resp.StatusCode != http.StatusOK || json.Unmarshal(text, &fields) != nil {
			return nil, fmt.Errorf("%s: HTTP %d: %s", method, resp.StatusCode, text)
		}
		return fields, nil
	}
	str := func(v any, path ...string) string {
		for _, key := range path {
			m, _ := v.(map[string]any)
			v = m[key]
		}
		s, _ := v.(string)
		return s
	}
	post := func(typeCode, account, amount, wantRejection, wantAvailable string) error {
		resp, err := call("PostTransaction", map[string]any{"typeCode": typeCode, "accountId": account, "amount": amount}, true)
		if err != nil {
			return err
		}
		if got := str(resp, "rejectionReason"); got != wantRejection {
			return fmt.Errorf("%s of %s: rejection %q, want %q", typeCode, amount, got, wantRejection)
		}
		if got := str(resp, "balance", "available"); got != wantAvailable {
			return fmt.Errorf("%s of %s: available %q, want %q", typeCode, amount, got, wantAvailable)
		}
		return nil
	}

	step("open a current account")
	opened, err := call("OpenAccount", map[string]any{"productCode": "current_account"}, true)
	account := str(opened, "accountId")
	if err != nil || account == "" {
		return errors.Join(err, errors.New("no account id"))
	}
	step("deposit 100.00, withdraw 25.00, try to withdraw 999.99")
	if err := post("DEPOSIT", account, "10000", "", "10000"); err != nil {
		return err
	}
	if err := post("WITHDRAWAL", account, "2500", "", "7500"); err != nil {
		return err
	}
	if err := post("WITHDRAWAL", account, "99999", "insufficient_funds", ""); err != nil {
		return err
	}
	step("balance and transactions")
	balance, err := call("GetBalance", map[string]any{"accountId": account}, false)
	if err != nil {
		return err
	}
	if got := str(balance, "balance", "booked"); got != "7500" {
		return fmt.Errorf("booked %q, want 7500", got)
	}
	list, err := call("ListTransactions", map[string]any{"accountId": account}, false)
	if err != nil {
		return err
	}
	if entries, _ := list["entries"].([]any); len(entries) != 2 || str(entries[0], "balanceAfter") != "7500" {
		return fmt.Errorf("entries %v, want the withdrawal and the deposit", list["entries"])
	}
	return nil
}
