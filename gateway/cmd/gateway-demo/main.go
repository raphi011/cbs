// Command gateway-demo is `make demo-gateway`: with the Ledger, Core, the
// relay, the simulated rail and the webhook sender of devstack running, a
// payment comes in on the rail for the IBAN of a new account, Core posts
// it, and its event arrives at the demo's own endpoint with a signature of
// the platform's key. Then the synthetic-tenant check runs one round on the
// same account. It exits non-zero when a step does not give the expected
// result.
package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/raphi011/cbs/devstack"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "demo-gateway: FAILED:", err)
		os.Exit(1)
	}
	fmt.Println("demo-gateway: ok")
}

// delivery is a request the endpoint got.
type delivery struct {
	header http.Header
	body   []byte
}

// verify is a receiver's check, from the contract alone: Ed25519 over
// "<Webhook-Id>.<Webhook-Timestamp>.<body>", in base64 after "v1a,".
func (d delivery) verify(key ed25519.PublicKey) bool {
	encoded, ok := strings.CutPrefix(d.header.Get("Webhook-Signature"), "v1a,")
	signature, err := base64.StdEncoding.DecodeString(encoded)
	signed := append([]byte(d.header.Get("Webhook-Id")+"."+d.header.Get("Webhook-Timestamp")+"."), d.body...)
	return ok && err == nil && ed25519.Verify(key, signed, signature)
}

func run() error {
	stack, err := devstack.Start(map[string]string{devstack.Demo: "maker", devstack.DemoChecker: "checker"})
	if err != nil {
		return err
	}
	defer stack.Stop()
	devstack.Step("gateway relay, gateway simrail, gateway webhooks")
	if err := errors.Join(stack.Relay(), stack.SimRail(), stack.Webhooks()); err != nil {
		return err
	}

	devstack.Step("the tenant's endpoint: a server of this demo, registered with gateway admin add-endpoint")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	deliveries := make(chan delivery, 100)
	go func() {
		_ = http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			deliveries <- delivery{r.Header, body}
		}))
	}()
	defer func() { _ = listener.Close() }()
	for _, addr := range []string{listener.Addr().String(), devstack.SyntheticAddr} {
		if _, err := stack.Gateway("admin", "add-endpoint", "-allow-private-endpoints", stack.TenantID, "http://"+addr+"/"); err != nil {
			return err
		}
	}
	printed, err := stack.Gateway("admin", "public-key")
	if err != nil {
		return err
	}
	keyID, encodedKey, _ := strings.Cut(printed, " ")
	key, err := base64.StdEncoding.DecodeString(encodedKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return fmt.Errorf("gateway admin public-key printed %q", printed)
	}
	fmt.Println("   the platform's key:", printed)

	devstack.Step("a current account, opened by " + devstack.Demo + " and approved by " + devstack.DemoChecker)
	maker, _, err := devstack.Token(devstack.Demo)
	if err != nil {
		return err
	}
	checker, _, err := devstack.Token(devstack.DemoChecker)
	if err != nil {
		return err
	}
	account, err := devstack.OpenAccount(stack.CoreAddr, maker, checker, "customer-1", "demo")
	if err != nil {
		return err
	}
	accountID, _ := account["accountId"].(string)
	iban := ""
	identifiers, _ := account["identifiers"].([]any)
	for _, v := range identifiers {
		if identifier, _ := v.(map[string]any); identifier["type"] == "iban" && identifier["status"] == "active" {
			iban, _ = identifier["value"].(string)
		}
	}
	if accountID == "" || iban == "" {
		return fmt.Errorf("account %v: want an id and an active IBAN", account)
	}
	fmt.Println("   account", accountID, "with the IBAN", iban)

	devstack.Step("a payment in of 10.00 on the simulated rail, for the IBAN")
	payment, _ := json.Marshal(map[string]any{"messages": []any{map[string]any{"paymentIn": map[string]any{
		"ref": "demo-pay-1", "identifier": iban, "amount": "1000", "counterpartyName": "Ada Payer", "referenceText": "invoice 1",
	}}}})
	req, _ := http.NewRequest(http.MethodPost, "http://"+devstack.SimRailAddr+"/cbs.gateway.v1.SimRailService/Deliver", bytes.NewReader(payment))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cbs-Tenant", stack.TenantID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	answer, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	fmt.Printf("-> Deliver %s\n   %s\n", payment, answer)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("deliver: HTTP %d: %s", resp.StatusCode, answer)
	}

	devstack.Step("the event transaction.posted arrives at the endpoint, signed")
	// The Ledger's events name its own account: account.opened says which
	// one that is. The rail's settlement account has a transaction.posted too.
	ledgerAccount, posted := "", map[string]delivery{} // by the account of the event
	timeout := time.After(60 * time.Second)
	for posted[ledgerAccount].body == nil {
		var d delivery
		select {
		case d = <-deliveries:
		case <-timeout:
			return errors.New("no transaction.posted for the account within a minute")
		}
		var event struct {
			Type, CorrelationID string
			AccountOpened       struct{ AccountID, LedgerAccountID string }
			TransactionPosted   struct {
				AccountID   string
				Transaction struct{ TypeCode string }
			}
		}
		if err := json.Unmarshal(d.body, &event); err != nil {
			return fmt.Errorf("a delivery that is not JSON: %s", d.body)
		}
		// Every delivery is signed, whatever its event.
		if !d.verify(key) || d.header.Get("Webhook-Key-Id") != keyID {
			return fmt.Errorf("the delivery of %s is not signed by the key %s: %v", event.Type, keyID, d.header)
		}
		switch {
		case event.Type == "account.opened" && event.AccountOpened.AccountID == accountID:
			ledgerAccount = event.AccountOpened.LedgerAccountID
		// The rail's reference of the payment is the correlation id.
		case event.Type == "transaction.posted" && event.CorrelationID == "demo-pay-1" && event.TransactionPosted.Transaction.TypeCode == "SIMRAIL_CREDIT":
			posted[event.TransactionPosted.AccountID] = d
		}
	}
	d := posted[ledgerAccount]
	fmt.Printf("<- %s\n   Webhook-Signature: %s\n", d.body, d.header.Get("Webhook-Signature"))
	// A changed body does not verify.
	if (delivery{d.header, append(d.body, ' ')}).verify(key) {
		return errors.New("the signature verifies a body that was changed")
	}
	balance, err := devstack.Call(stack.CoreAddr, maker, "GetBalance", map[string]any{"accountId": accountID})
	if err != nil {
		return err
	}
	if booked, _ := balance["balance"].(map[string]any)["booked"].(string); booked != "1000" {
		return fmt.Errorf("booked %q, want 1000", booked)
	}

	devstack.Step("gateway synthetic: one round of the synthetic-tenant check on the account")
	out, err := stack.Synthetic(accountID, encodedKey, 1)
	fmt.Print(out)
	return err
}
