// Command ledger-demo is `make demo-ledger`: it builds and starts the Ledger
// against the Postgres from `make up` and walks through its API over
// HTTP/JSON. It exits non-zero when a step does not give the expected result.
package main

import (
	"bytes"
	"cmp"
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
		fmt.Fprintln(os.Stderr, "demo-ledger: FAILED:", err)
		os.Exit(1)
	}
	fmt.Println("demo-ledger: ok")
}

func devDSN(role string) string {
	return fmt.Sprintf("postgres://%[1]s:%[1]s@localhost:54329/cbs_ledger?sslmode=disable", role)
}

func randomHex() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

func run() (err error) {
	dir, err := os.MkdirTemp("", "ledger-demo")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	binary := filepath.Join(dir, "ledger")
	keyFile := filepath.Join(dir, "root.key")
	if err := os.WriteFile(keyFile, []byte(randomHex()), 0o600); err != nil {
		return err
	}
	// A free port: taken and given back, then passed to the Ledger.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	addr := l.Addr().String()
	_ = l.Close()

	// Dev keys, made for this run: the demo stores no personal field.
	env := append(os.Environ(),
		"LEDGER_OWNER_DSN="+cmp.Or(os.Getenv("LEDGER_OWNER_DSN"), devDSN("ledger_owner")),
		"LEDGER_APP_DSN="+cmp.Or(os.Getenv("LEDGER_APP_DSN"), devDSN("ledger_app")),
		"LEDGER_FIELD_KEYS=demo:"+randomHex(),
	)
	command := func(name string, args ...string) *exec.Cmd {
		c := exec.Command(name, args...)
		c.Env, c.Stderr = env, os.Stderr
		return c
	}
	step("build the ledger binary")
	if err := command("go", "build", "-o", binary, "./ledger/cmd/ledger").Run(); err != nil {
		return err
	}
	step("ledger maintain (migrations and partitions, as ledger_owner)")
	if err := command(binary, "maintain").Run(); err != nil {
		return fmt.Errorf("maintain (is the Postgres from `make up` running?): %w", err)
	}
	step("ledger admin create-tenant")
	out, err := command(binary, "admin", "create-tenant").Output()
	if err != nil {
		return err
	}
	tenantID := strings.TrimSpace(string(out))
	fmt.Println("   tenant", tenantID)

	step("ledger serve on " + addr)
	server := command(binary, "serve", "-addr", addr, "-root-key-file", keyFile, "-root-dir", filepath.Join(dir, "roots"))
	if err := server.Start(); err != nil {
		return err
	}
	exited := make(chan error, 1)
	go func() { exited <- server.Wait() }()
	defer func() {
		_ = server.Process.Signal(syscall.SIGTERM)
		if werr := <-exited; err == nil && werr != nil {
			err = fmt.Errorf("ledger serve did not stop cleanly: %w", werr)
		}
	}()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			return errors.New("the Ledger did not start listening")
		}
	}

	// call sends one request as JSON and returns the response's fields.
	keys := 0
	call := func(method string, request map[string]any, command bool) (map[string]any, error) {
		if command {
			keys++
			request["meta"] = map[string]any{"idempotencyKey": fmt.Sprintf("demo-%d", keys), "actor": "demo"}
		}
		body, _ := json.Marshal(request)
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/cbs.ledger.v1.LedgerService/"+method, bytes.NewReader(body))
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
		if reason, _ := fields["rejectionReason"].(string); reason != "" {
			return nil, fmt.Errorf("%s: rejected: %s", method, reason)
		}
		return fields, nil
	}
	// str reads a string at a path of object keys, "" if there is none.
	str := func(v any, path ...string) string {
		for _, key := range path {
			m, _ := v.(map[string]any)
			v = m[key]
		}
		s, _ := v.(string)
		return s
	}

	today := time.Now().UTC()
	date, nextDate := today.Format(time.DateOnly), today.AddDate(0, 0, 1).Format(time.DateOnly)

	calendar, err := call("CreateCalendar", map[string]any{"currentBusinessDate": date}, true)
	if err != nil {
		return err
	}
	entity, err := call("CreateEntity", map[string]any{"code": "BANK"}, true)
	if err != nil {
		return err
	}
	asset, err := call("CreateAsset", map[string]any{
		"code": "EUR", "class": "ASSET_CLASS_FIAT", "scale": 2, "rounding": "ROUNDING_HALF_EVEN", "minUnit": "1",
		"calendarId": str(calendar, "calendarId"),
	}, true)
	if err != nil {
		return err
	}
	entityID, assetID := str(entity, "entityId"), str(asset, "assetId")
	open := func(checked bool) (string, error) {
		account, err := call("OpenAccount", map[string]any{"entityId": entityID, "assetId": assetID, "checked": checked}, true)
		return str(account, "accountId"), err
	}
	internal, err := open(false)
	if err != nil {
		return err
	}
	customer, err := open(true)
	if err != nil {
		return err
	}
	posting := func(account, direction, amount string) map[string]any {
		return map[string]any{"accountId": account, "entityId": entityID, "assetId": assetID, "direction": direction, "amount": amount}
	}

	step("post: a deposit of 100.00 to the customer account")
	if _, err := call("PostTransaction", map[string]any{"typeCode": "DEPOSIT", "postings": []any{
		posting(internal, "DIRECTION_DEBIT", "10000"), posting(customer, "DIRECTION_CREDIT", "10000"),
	}}, true); err != nil {
		return err
	}
	step("hold: an authorisation of 30.00")
	hold, err := call("CreateHold", map[string]any{"accountId": customer, "kind": "HOLD_KIND_AUTHORISATION", "amount": "3000"}, true)
	if err != nil {
		return err
	}
	if got := str(hold, "balance", "available"); got != "7000" {
		return fmt.Errorf("available after the hold is %q, want 7000", got)
	}
	step("capture: 25.00 of the hold, the rest is released")
	capture, err := call("CaptureHold", map[string]any{
		"accountId": customer, "holdId": str(hold, "hold", "holdId"), "amount": "2500", "remainder": "REMAINDER_RELEASE", "typeCode": "CARD",
		"postings": []any{posting(customer, "DIRECTION_DEBIT", "2500"), posting(internal, "DIRECTION_CREDIT", "2500")},
	}, true)
	if err != nil {
		return err
	}
	step("reverse: the capture")
	if _, err := call("ReverseTransaction", map[string]any{"transactionId": str(capture, "transactionId"), "overdraw": "OVERDRAW_REJECT"}, true); err != nil {
		return err
	}
	step("close the day")
	closed, err := call("CloseDay", map[string]any{"calendarId": str(calendar, "calendarId"), "businessDate": date, "nextBusinessDate": nextDate}, true)
	if err != nil {
		return err
	}
	if got := str(closed, "currentBusinessDate"); got != nextDate {
		return fmt.Errorf("business date after the close is %q, want %s", got, nextDate)
	}

	step("balances and chain")
	balances, err := call("GetBalances", map[string]any{"accountIds": []string{customer}}, false)
	if err != nil {
		return err
	}
	list, _ := balances["balances"].([]any)
	if len(list) != 1 || str(list[0], "booked") != "10000" || str(list[0], "available") != "10000" || str(list[0], "pendingDebit") != "0" {
		return fmt.Errorf("customer balance %v, want booked and available 10000 and nothing pending", list)
	}
	for _, account := range []string{internal, customer} {
		verified, err := call("VerifyChain", map[string]any{"accountId": account}, false)
		if err != nil {
			return err
		}
		// Three postings each: deposit, capture, reversal.
		if verified["valid"] != true || str(verified, "postings") != "3" {
			return fmt.Errorf("VerifyChain of %s: %v, want valid with 3 postings", account, verified)
		}
	}
	return nil
}

func step(what string) { fmt.Println("== " + what) }
