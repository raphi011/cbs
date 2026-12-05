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
	"strings"
	"time"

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
	stack, err := devstack.Start(map[string]string{devstack.Demo: "maker", devstack.DemoChecker: "checker"},
		// An intent is stuck within seconds, not minutes.
		"-recovery-interval", "1s", "-recovery-age", "1s", "-recovery-attempts", "2")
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
			request["meta"] = map[string]any{"idempotencyKey": fmt.Sprintf("demo-%d", keys), "issuedAt": time.Now().UTC().Format(time.RFC3339Nano)}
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
	requested, err := call("OpenAccount", map[string]any{"productCode": "current_account", "entityCode": "MAIN", "partyId": "customer-1"}, true)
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

	devstack.Step("the Ledger is down: a deposit gets no answer, and recovery gives up on its intent")
	stack.StopLedger()
	if _, err := call("PostTransaction", map[string]any{"typeCode": "DEPOSIT", "accountId": account, "amount": "100"}, true); err == nil || !strings.Contains(err.Error(), "unavailable") {
		return fmt.Errorf("a deposit without the Ledger: %v, want unavailable", err)
	}
	var stuck []any
	for deadline := time.Now().Add(30 * time.Second); len(stuck) == 0; time.Sleep(500 * time.Millisecond) {
		if time.Now().After(deadline) {
			return errors.New("the intent did not get stuck")
		}
		queue, err := call("ListStuckIntents", map[string]any{}, false)
		if err != nil {
			return err
		}
		stuck, _ = queue["intents"].([]any)
	}
	devstack.Step("the Ledger is back: it never saw the deposit, so the maker resolves the intent as failed and enters the deposit again")
	if err := stack.StartLedger(); err != nil {
		return err
	}
	resolved, err := call("ResolveIntent", map[string]any{"intentId": str(stuck[0], "intentId")}, true)
	if err != nil || str(resolved, "resolution") != "failed" {
		return errors.Join(err, fmt.Errorf("resolution %q, want failed", str(resolved, "resolution")))
	}
	if err := post("DEPOSIT", account, "100", "", "7600"); err != nil {
		return err
	}

	// approved sends a command that needs a checker and has the checker approve it.
	approved := func(method string, body map[string]any) error {
		body["accountId"] = account
		requested, err := call(method, body, true)
		if err != nil || str(requested, "approvalId") == "" {
			return errors.Join(err, fmt.Errorf("%s: no approval id", method))
		}
		token = checker
		resp, err := call("Approve", map[string]any{"approvalId": str(requested, "approvalId")}, true)
		token = maker
		if err == nil && str(resp, "rejectionReason") != "" {
			err = fmt.Errorf("%s: %s", method, str(resp, "rejectionReason"))
		}
		return err
	}
	devstack.Step("block debits: a withdrawal is refused; unblock through the checker")
	if _, err := call("BlockAccount", map[string]any{"accountId": account, "debits": true}, true); err != nil {
		return err
	}
	if err := post("WITHDRAWAL", account, "100", "debits_blocked", ""); err != nil {
		return err
	}
	if err := approved("UnblockAccount", map[string]any{"debits": true}); err != nil {
		return err
	}
	devstack.Step("freeze by court order, through the checker: nothing is spendable, a deposit is held; unfreeze")
	if err := approved("FreezeAccount", map[string]any{"authorityRef": "demo order"}); err != nil {
		return err
	}
	if err := post("WITHDRAWAL", account, "100", "debits_blocked", ""); err != nil {
		return err
	}
	if err := post("DEPOSIT", account, "100", "", "0"); err != nil {
		return err
	}
	if err := approved("UnfreezeAccount", map[string]any{}); err != nil {
		return err
	}
	if balance, err = call("GetBalance", map[string]any{"accountId": account}, false); err != nil {
		return err
	}
	if got := str(balance, "balance", "available"); got != "7700" {
		return fmt.Errorf("available after the freeze %q, want 7700", got)
	}
	devstack.Step("a manual adjustment: credit 5.00, approved by the checker")
	adjustment := map[string]any{"direction": "DIRECTION_CREDIT", "amount": "500", "reasonCode": "GOODWILL", "documentRef": "demo"}
	if err := approved("PostManualAdjustment", adjustment); err != nil {
		return err
	}
	devstack.Step("closure: approved; it cannot complete before the fee for the account's days of this month")
	if err := approved("CloseAccount", map[string]any{}); err != nil {
		return err
	}
	// The scheduler does both steps below by itself within a minute; the
	// demo does not wait for it, and takes either as done.
	if _, err := call("CompleteClosure", map[string]any{"accountId": account}, true); err != nil {
		return err
	}
	if _, err := call("ChargeFee", map[string]any{"accountId": account}, true); err != nil {
		return err
	}
	shown, err := call("GetAccount", map[string]any{"accountId": account}, false)
	if err != nil {
		return err
	}
	fees, _ := shown["account"].(map[string]any)["fees"].([]any)
	if len(fees) != 1 || str(fees[0], "charged") == "0" || str(fees[0], "charged") != str(fees[0], "amount") || str(shown, "account", "status") != "closing" {
		return fmt.Errorf("account %v: want it closing with one fee, charged in full", shown["account"])
	}
	devstack.Step("pay out the rest by an adjustment; the closure completes")
	if balance, err = call("GetBalance", map[string]any{"accountId": account}, false); err != nil {
		return err
	}
	payout := map[string]any{"direction": "DIRECTION_DEBIT", "amount": str(balance, "balance", "booked"), "reasonCode": "PAYOUT", "documentRef": "demo"}
	if err := approved("PostManualAdjustment", payout); err != nil {
		return err
	}
	if _, err := call("CompleteClosure", map[string]any{"accountId": account}, true); err != nil {
		return err
	}
	if shown, err = call("GetAccount", map[string]any{"accountId": account}, false); err != nil {
		return err
	}
	if got := str(shown, "account", "status"); got != "closed" {
		return fmt.Errorf("the account is %s, want closed", got)
	}
	return nil
}
