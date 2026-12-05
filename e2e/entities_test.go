package e2e

import (
	"strings"
	"testing"

	"connectrpc.com/connect"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/ledger/ledgertest"
)

// A second legal entity: from the maker's request to an account in it with
// an IBAN of its own range, with the job that opens its internal accounts
// stopped half way; then an asset added for both entities.
func TestEntities(t *testing.T) {
	e := newEnv(t)
	mainAccount := e.open()
	entity := func(code string) *corev1.Entity {
		t.Helper()
		for _, got := range call(t, e.c.ListEntities, &corev1.ListEntitiesRequest{}).Entities {
			if got.Code == code {
				return got
			}
		}
		t.Fatalf("no entity %s", code)
		return nil
	}
	request := func(code, country, currency, bank string) *corev1.CreateEntityResponse {
		t.Helper()
		return call(t, e.c.CreateEntity, &corev1.CreateEntityRequest{
			Meta: e.meta(), Code: code, Name: code + " Bank", Country: country, FunctionalCurrency: currency, BankCode: bank, AccountDigits: 10,
		})
	}
	copyTo := func(product, from, to string) string {
		t.Helper()
		return call(t, e.c.CopyProduct, &corev1.CopyProductRequest{Meta: e.meta(), ProductCode: product, FromEntityCode: from, ToEntityCode: to}).RejectionReason
	}
	// The ledger accounts of an entity, or of an asset.
	atLedger := func(column, value string) int {
		t.Helper()
		type n struct{ N int }
		return queryDB[n](e, ledgertest.DSN(e.ledgerDB, "ledger_app"), "SELECT count(*)::int FROM accounts WHERE "+column+" = $1", value)[0].N
	}
	dispatch := func() error {
		_, _, _, err := e.core.Dispatch(ctx)
		return err
	}

	if got := entity(coreapp.EntityMain); got.Status != "active" || got.EntityId == "" || got.Name != "MAIN" || got.Country != "AT" ||
		got.FunctionalCurrency != "EUR" || got.BankCode != "99999" || got.AccountDigits != 11 {
		t.Errorf("the entity of the bootstrap: %v", got)
	}
	for what, got := range map[string]*corev1.CreateEntityResponse{
		"entity_code_exists": request(coreapp.EntityMain, "DE", "EUR", "10020030"),
		"asset_not_found":    request("DE", "DE", "USD", "10020030"),
		"bank_code_exists":   request("DE", "AT", "EUR", "99999"),
	} {
		if got.RejectionReason != what || got.ApprovalId != "" {
			t.Errorf("want %s: %v", what, got)
		}
	}
	for what, bad := range map[string]*corev1.CreateEntityRequest{
		"no code":          {Name: "n", Country: "DE", FunctionalCurrency: "EUR", BankCode: "1", AccountDigits: 10},
		"no name":          {Code: "X", Country: "DE", FunctionalCurrency: "EUR", BankCode: "1", AccountDigits: 10},
		"a small country":  {Code: "X", Name: "n", Country: "de", FunctionalCurrency: "EUR", BankCode: "1", AccountDigits: 10},
		"no currency":      {Code: "X", Name: "n", Country: "DE", BankCode: "1", AccountDigits: 10},
		"no bank code":     {Code: "X", Name: "n", Country: "DE", FunctionalCurrency: "EUR", AccountDigits: 10},
		"no digits":        {Code: "X", Name: "n", Country: "DE", FunctionalCurrency: "EUR", BankCode: "1"},
		"19 digits":        {Code: "X", Name: "n", Country: "DE", FunctionalCurrency: "EUR", BankCode: "1", AccountDigits: 19},
		"a long bank code": {Code: "X", Name: "n", Country: "DE", FunctionalCurrency: "EUR", BankCode: "1234567890123", AccountDigits: 10},
	} {
		bad.Meta = e.meta()
		if code := codeOf(e.c.CreateEntity, bad); code != connect.CodeInvalidArgument {
			t.Errorf("creating an entity with %s: %v", what, code)
		}
	}

	// Two requests for one code wait; the first approved has it.
	first, second := request("DE", "DE", "EUR", "10020030"), request("DE", "DE", "EUR", "10020030")
	if first.RejectionReason != "" || first.ApprovalId == "" || second.ApprovalId == "" {
		t.Fatalf("requests: %v, %v", first, second)
	}
	if got := e.decide(first.ApprovalId); got.RejectionReason != "" {
		t.Fatalf("approving the entity: %v", got)
	}
	if got := e.decide(second.ApprovalId); got.RejectionReason != "entity_code_exists" {
		t.Errorf("approving the second request for the code: %v", got)
	}
	de := entity("DE")
	if de.Status != "creating" || de.EntityId == "" || de.Name != "DE Bank" || de.Country != "DE" || de.BankCode != "10020030" || de.AccountDigits != 10 {
		t.Fatalf("the entity before its internal accounts: %v", de)
	}
	if got := copyTo(coreapp.ProductCurrentAccount, coreapp.EntityMain, "DE"); got != "entity_not_active" {
		t.Errorf("a product for an entity that is creating: %q", got)
	}

	// The job stops half way: the Ledger opens the accounts, Core never
	// hears of them. Repeated, it gets the same accounts.
	e.link.only.Store("OpenAccount")
	e.link.fault.Store(loseResponse)
	if err := dispatch(); err == nil {
		t.Error("the job succeeded without the Ledger's answer")
	}
	e.link.fault.Store("")
	e.link.only.Store("")
	if got := entity("DE"); got.Status != "creating" {
		t.Errorf("the entity after the job failed: %v", got)
	}
	main := entity(coreapp.EntityMain)
	rules := atLedger("entity_id", main.EntityId) - 1 // the internal accounts of an entity: MAIN has one customer account too
	if err := dispatch(); err != nil {
		t.Fatal(err)
	}
	if got := entity("DE"); got.Status != "active" {
		t.Errorf("the entity after the job: %v", got)
	}
	if err := dispatch(); err != nil {
		t.Fatal(err)
	}
	if got := atLedger("entity_id", de.EntityId); got != rules || rules < 3 {
		t.Errorf("the entity has %d accounts at the Ledger, want the %d of MAIN", got, rules)
	}

	for what, got := range map[string]string{
		"product_not_found": copyTo("nope", coreapp.EntityMain, "DE"),
		"entity_not_found":  copyTo(coreapp.ProductCurrentAccount, "FR", "DE"),
		"product_exists":    copyTo(coreapp.ProductCurrentAccount, coreapp.EntityMain, coreapp.EntityMain),
	} {
		if got != what {
			t.Errorf("copying a product: %q, want %s", got, what)
		}
	}
	open := func(entityCode string) *corev1.OpenAccountResponse {
		t.Helper()
		return call(t, e.c.OpenAccount, &corev1.OpenAccountRequest{
			Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, EntityCode: entityCode, PartyId: party,
		})
	}
	if got := open("DE"); got.RejectionReason != "product_not_found" {
		t.Errorf("opening before the entity has the product: %v", got)
	}
	if got := open("FR"); got.RejectionReason != "entity_not_found" {
		t.Errorf("opening in an entity that does not exist: %v", got)
	}
	if got := copyTo(coreapp.ProductCurrentAccount, coreapp.EntityMain, "DE"); got != "" {
		t.Fatalf("copying the product: %q", got)
	}
	if got := copyTo(coreapp.ProductCurrentAccount, coreapp.EntityMain, "DE"); got != "product_exists" {
		t.Errorf("copying the product twice: %q", got)
	}

	// The copy is for the kinds of party the product is for.
	call(t, e.c.SetPartyStatus, &corev1.SetPartyStatusRequest{Meta: e.meta(), PartyId: "acme", Kind: corev1.PartyKind_PARTY_KIND_LEGAL, Status: corev1.PartyStatus_PARTY_STATUS_VERIFIED})
	if got := call(t, e.c.OpenAccount, &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, EntityCode: "DE", PartyId: "acme"}); got.RejectionReason != "party_kind_not_eligible" {
		t.Errorf("a company on the copied current account: %v", got)
	}

	// An account of the new entity: its own IBANs from 1, its own books.
	opening := open("DE")
	if opening.RejectionReason != "" || !strings.HasPrefix(opening.Iban, "DE") || !strings.HasSuffix(opening.Iban, "100200300000000001") {
		t.Fatalf("opening in the new entity: %v", opening)
	}
	account := e.approve(opening.ApprovalId).AccountId
	if got := e.account(account); got.Status != "active" || got.Identifiers[0].Value != opening.Iban {
		t.Errorf("the account of the new entity: %v", got)
	}
	if got := call(t, e.c.PostTransaction, e.post(coreapp.TypeDeposit, account, "500")); got.RejectionReason != "" {
		t.Fatalf("a deposit in the new entity: %v", got)
	}
	e.wantBooked(account, "500")
	e.wantBooked(mainAccount, "0")
	type books struct {
		Entity string
		Sum    string
	}
	posted := queryDB[books](e, ledgertest.DSN(e.ledgerDB, "ledger_app"),
		"SELECT entity_id::text, sum(CASE direction WHEN 'D' THEN -amount ELSE amount END)::text FROM postings GROUP BY 1")
	if len(posted) != 1 || posted[0] != (books{de.EntityId, "0"}) {
		t.Errorf("postings per entity: %v, want those of the new entity alone, balanced", posted)
	}
	if got := entity(coreapp.EntityMain); got.BankCode != "99999" {
		t.Errorf("the first entity afterwards: %v", got)
	}

	// An asset added later gets its internal accounts in both entities.
	btc := call(t, e.c.AddAsset, &corev1.AddAssetRequest{
		Meta: e.meta(), Code: "BTC", Class: corev1.AssetClass_ASSET_CLASS_CRYPTO, Scale: 8, CalendarId: e.calendar().CalendarId,
	})
	if err := dispatch(); err != nil {
		t.Fatal(err)
	}
	if got := atLedger("asset_id", btc.AssetId); got != 2*rules {
		t.Errorf("the new asset has %d accounts at the Ledger, want %d", got, 2*rules)
	}
}
