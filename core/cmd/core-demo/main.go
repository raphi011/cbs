// Command core-demo is `make demo-core`: with the Ledger and Core of
// devstack running, a maker asks for a current account, a checker approves
// it, and the maker posts to it, over HTTP/JSON. It exits non-zero when a
// step does not give the expected result.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/raphi011/cbs/devstack"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "demo-core: FAILED:", err)
		os.Exit(1)
	}
	fmt.Println("demo-core: ok")
}

func run() error {
	stack, err := devstack.Start(map[string]string{devstack.Demo: "maker", devstack.DemoChecker: "checker"})
	if err != nil {
		return err
	}
	defer stack.Stop()
	coreAddr := stack.CoreAddr
	devstack.Step("sign in as " + devstack.Demo + " and " + devstack.DemoChecker + " at Dex")
	maker, _, err := devstack.Token(devstack.Demo)
	if err != nil {
		return err
	}
	checker, _, err := devstack.Token(devstack.DemoChecker)
	if err != nil {
		return fmt.Errorf("%w (a Dex started before this user existed needs `docker compose restart dex`)", err)
	}
	token := maker

	// call sends one request as JSON and returns the response's fields.
	keys := 0
	call := func(method string, request map[string]any, command bool) (map[string]any, error) {
		if command {
			keys++
			request["meta"] = map[string]any{"idempotencyKey": fmt.Sprintf("demo-%d", keys)}
		}
		body, _ := json.Marshal(request)
		req, _ := http.NewRequest(http.MethodPost, "http://"+coreAddr+"/cbs.core.v1.CoreService/"+method, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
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

	devstack.Step("verify the customer, ask for a current account")
	if _, err := call("SetPartyStatus", map[string]any{"partyId": "customer-1", "status": "PARTY_STATUS_VERIFIED"}, true); err != nil {
		return err
	}
	requested, err := call("OpenAccount", map[string]any{"productCode": "current_account", "partyId": "customer-1"}, true)
	approval := str(requested, "approvalId")
	if err != nil || approval == "" {
		return errors.Join(err, errors.New("no approval id"))
	}
	devstack.Step("the maker cannot approve it; the checker does")
	if _, err := call("Approve", map[string]any{"approvalId": approval}, true); err == nil {
		return errors.New("the maker approved their own request")
	}
	token = checker
	opened, err := call("Approve", map[string]any{"approvalId": approval}, true)
	token = maker
	account := str(opened, "accountId")
	if err != nil || account == "" {
		return errors.Join(err, errors.New("no account id"))
	}
	devstack.Step("deposit 100.00, withdraw 25.00, try to withdraw 999.99")
	if err := post("DEPOSIT", account, "10000", "", "10000"); err != nil {
		return err
	}
	if err := post("WITHDRAWAL", account, "2500", "", "7500"); err != nil {
		return err
	}
	if err := post("WITHDRAWAL", account, "99999", "insufficient_funds", ""); err != nil {
		return err
	}
	devstack.Step("balance and transactions")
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
