package e2e

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/core/coretest"
	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/platform/tenant"
	"github.com/raphi011/cbs/platform/testdb"
)

// query reads Core's database as core_app, in the env's tenant.
func query[T any](e *env, sql string, args ...any) []T {
	e.t.Helper()
	return queryDB[T](e, coretest.DSN(e.coreDB, "core_app"), sql, args...)
}

// queryDB reads a database in the env's tenant.
func queryDB[T any](e *env, dsn, sql string, args ...any) []T {
	e.t.Helper()
	router := tenant.Router{Default: testdb.Pool(e.t, dsn)}
	var out []T
	err := router.InTx(tenant.With(ctx, e.tenant), func(tx pgx.Tx) (err error) {
		rows, _ := tx.Query(ctx, sql, args...)
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[T])
		return err
	})
	if err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return out
}

// The authorisation matrix: every operation of CoreService, called by the
// maker, the checker, a user without a role, and callers without a token
// Core accepts.
func TestAuthorisation(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	makerToken, maker := signIn(t, devstack.Maker)
	checkerToken, _ := signIn(t, devstack.Checker)
	outsiderToken, _ := signIn(t, devstack.Outsider)
	// The maker, signed in at another client of the same issuer.
	otherClient, _, err := devstack.TokenAs(devstack.OtherClientID, devstack.OtherClientSecret, devstack.Maker)
	if err != nil {
		t.Fatal(err)
	}

	// A request of each operation that is accepted from a caller who may
	// send it, and who may.
	type operation struct {
		request        string
		maker, checker bool
	}
	// Two approvals for the checker to decide on.
	var pending [2]string
	for i := range pending {
		pending[i] = call(t, e.c.SetOverdraftLimit, &corev1.SetOverdraftLimitRequest{Meta: e.meta(), AccountId: account, Limit: "7"}).ApprovalId
	}
	on := `{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "accountId": "` + account + `"`
	iban := e.account(account).Identifiers[0].Value
	operations := map[string]operation{
		"OpenAccount":           {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "productCode": "current_account", "entityCode": "MAIN", "partyId": "p"}`, true, false},
		"PostTransaction":       {on + `, "typeCode": "DEPOSIT", "amount": "5"}`, true, false},
		"SetPartyStatus":        {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "partyId": "p", "status": "PARTY_STATUS_VERIFIED"}`, true, false},
		"BlockAccount":          {on + `, "debits": true}`, true, false},
		"UnblockAccount":        {on + `, "debits": true}`, true, false},
		"FreezeAccount":         {on + `}`, true, false},
		"UnfreezeAccount":       {on + `}`, true, false},
		"SetOverdraftLimit":     {on + `, "limit": "10"}`, true, false},
		"PostManualAdjustment":  {on + `, "direction": "DIRECTION_CREDIT", "amount": "1", "reasonCode": "r", "documentRef": "d"}`, true, false},
		"SetPartyRole":          {on + `, "partyId": "q", "role": "PARTY_ROLE_SIGNATORY"}`, true, false},
		"CloseAccount":          {on + `}`, true, false},
		"CompleteClosure":       {on + `}`, true, false},
		"ResolveIntent":         {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "intentId": "` + account + `"}`, true, false},
		"RetryJob":              {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "jobId": "1"}`, true, false},
		"SetCalendarDay":        {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "calendarId": "` + account + `", "day": "2026-02-02"}`, true, false},
		"ChargeFee":             {on + `}`, true, false},
		"Approve":               {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "approvalId": "` + pending[0] + `"}`, false, true},
		"Reject":                {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "approvalId": "` + pending[1] + `"}`, false, true},
		"GetAccount":            {`{"accountId": "` + account + `"}`, true, true},
		"ListAccounts":          {`{}`, true, true},
		"GetBalance":            {`{"accountId": "` + account + `"}`, true, true},
		"ListTransactions":      {`{"accountId": "` + account + `"}`, true, true},
		"ListApprovals":         {`{}`, true, true},
		"ListStuckIntents":      {`{}`, true, true},
		"ListFailedJobs":        {`{}`, true, true},
		"ListCalendars":         {`{}`, true, true},
		"AssignIdentifier":      {on + `, "type": "iban"}`, true, false},
		"RetireIdentifier":      {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "type": "legacy", "value": "x"}`, true, false},
		"MoveIdentifier":        {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "type": "legacy", "value": "x", "toAccountId": "` + account + `"}`, true, false},
		"AddAsset":              {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "code": "USD", "class": "ASSET_CLASS_FIAT", "scale": 2, "calendarId": "` + account + `"}`, true, false},
		"SetAssetStatus":        {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "assetId": "` + account + `", "status": "ASSET_STATUS_DELISTED"}`, true, false},
		"ResolveIdentifier":     {`{"type": "iban", "value": "` + iban + `"}`, true, true},
		"ListIdentifierHistory": {`{"type": "iban", "value": "` + iban + `"}`, true, true},
		"CreateEntity":          {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "code": "DE", "name": "n", "country": "DE", "functionalCurrency": "EUR", "bankCode": "1", "accountDigits": 10}`, true, false},
		"CopyProduct":           {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "productCode": "current_account", "fromEntityCode": "MAIN", "toEntityCode": "MAIN"}`, true, false},
		"ListEntities":          {`{}`, true, true},
		"ListAssets":            {`{}`, true, true},
		"ClearSuspenseItem":     {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "itemId": "` + account + `", "returnToSender": true}`, true, false},
		"ListSuspenseItems":     {`{}`, true, true},
		"SetHookPolicy":         {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "typeCode": "DEPOSIT", "mode": "HOOK_MODE_FAIL_CLOSED", "timeoutMs": 100}`, true, false},
		"ListHookPolicies":      {`{}`, true, true},
		"ListHookDecisions":     {`{}`, true, true},
		// A rail's: no member of staff.
		"CreateHold":              {on + `, "amount": "1"}`, false, false},
		"CaptureHold":             {on + `, "holdId": "` + account + `", "amount": "1", "typeCode": "SIMRAIL_DEBIT"}`, false, false},
		"ReleaseHold":             {on + `, "holdId": "` + account + `"}`, false, false},
		"PostInternalTransaction": {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "typeCode": "SIMRAIL_SETTLE_IN", "assetCode": "EUR", "entityCode": "MAIN", "amount": "1"}`, false, false},
		"OpenSuspenseItem":        {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "reason": "SUSPENSE_REASON_UNKNOWN_ACCOUNT", "typeCode": "SIMRAIL_SUSPENSE_UNKNOWN_ACCOUNT", "assetCode": "EUR", "entityCode": "MAIN", "amount": "1", "details": {"endToEndRef": "r"}}`, false, false},
	}
	methods := corev1.File_cbs_core_v1_core_proto.Services().ByName("CoreService").Methods()
	if methods.Len() != len(operations) {
		t.Fatalf("CoreService has %d operations, the matrix %d", methods.Len(), len(operations))
	}

	keys := 0
	status := func(method, request, token string) int {
		keys++
		req, _ := http.NewRequest(http.MethodPost, "http://"+e.core.Addr()+"/cbs.core.v1.CoreService/"+method,
			strings.NewReader(strings.NewReplacer("KEY", "matrix-"+strconv.Itoa(keys), "ISSUED", e.clock.Now().UTC().Format(time.RFC3339Nano)).Replace(request)))
		req.Header.Set("Content-Type", "application/json")
		// What chunk 1 trusted. It names no caller any more.
		req.Header.Set(tenant.Header, e.tenant.String())
		if token != "" {
			req.Header.Set("Authorization", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	allowed := map[bool]int{true: http.StatusOK, false: http.StatusForbidden}
	// The maker's token with another signature: one character changed, not
	// the last, whose low bits are padding.
	at := len(makerToken) - 10
	forged := makerToken[:at] + map[bool]string{true: "A", false: "B"}[makerToken[at] != 'A'] + makerToken[at+1:]
	for i := range methods.Len() {
		name := string(methods.Get(i).Name())
		op, ok := operations[name]
		if !ok {
			t.Errorf("%s is not in the matrix", name)
			continue
		}
		for caller, c := range map[string]struct {
			token string
			want  int
		}{
			"the maker":             {"Bearer " + makerToken, allowed[op.maker]},
			"the checker":           {"Bearer " + checkerToken, allowed[op.checker]},
			"a user without a role": {"Bearer " + outsiderToken, http.StatusForbidden},
			"the maker with a token for another client": {"Bearer " + otherClient, http.StatusUnauthorized},
			"no token":                       {"", http.StatusUnauthorized},
			"a token with another signature": {"Bearer " + forged, http.StatusUnauthorized},
			"something that is not a token":  {"Bearer not.a.token", http.StatusUnauthorized},
			"the token under another scheme": {"Basic " + makerToken, http.StatusUnauthorized},
		} {
			if got := status(name, op.request, c.token); got != c.want {
				t.Errorf("%s by %s: HTTP %d, want %d", name, caller, got, c.want)
			}
		}
	}

	// Each command was executed once, by the one who may send it, under their
	// subject; open, the two limit requests above and the matrix account for
	// the counts.
	_, checker := signIn(t, devstack.Checker)
	type command struct {
		Type, Actor string
		N           int64
	}
	got := query[command](e, "SELECT command_type, actor, count(*) FROM command_log GROUP BY 1, 2 ORDER BY 1, 2")
	want := []command{
		{"AddAsset", maker, 1}, {"Approve", checker, 2}, {"AssignIdentifier", maker, 1}, {"BlockAccount", maker, 1}, {"ChargeFee", maker, 1}, {"ClearSuspenseItem", maker, 1}, {"CloseAccount", maker, 1}, {"CompleteClosure", maker, 1},
		{"CopyProduct", maker, 1}, {"CreateEntity", maker, 1}, {"FreezeAccount", maker, 1},
		{"MoveIdentifier", maker, 1}, {"OpenAccount", maker, 2}, {"PostManualAdjustment", maker, 1}, {"PostTransaction", maker, 1}, {"Reject", checker, 1},
		{"ResolveIntent", maker, 1}, {"RetireIdentifier", maker, 1}, {"RetryJob", maker, 1}, {"SetAssetStatus", maker, 1}, {"SetCalendarDay", maker, 1}, {"SetHookPolicy", maker, 1}, {"SetOverdraftLimit", maker, 3}, {"SetPartyRole", maker, 1}, {"SetPartyStatus", maker, 2}, {"UnblockAccount", maker, 1}, {"UnfreezeAccount", maker, 1},
	}
	if len(got) != len(want) {
		t.Fatalf("command log: %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("command log row %d: %v, want %v", i, got[i], want[i])
		}
	}
	if entries := e.entries(account); len(entries) != 1 || entries[0].Amount != "5" {
		t.Errorf("entries: %v", entries)
	}
}

// A query that shows an account leaves a row saying who was shown it. One
// that shows nothing leaves none.
func TestReadAudit(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	_, maker := signIn(t, devstack.Maker)
	_, checker := signIn(t, devstack.Checker)
	asChecker := e.as(devstack.Checker)

	call(t, e.c.GetAccount, &corev1.GetAccountRequest{AccountId: account})
	call(t, asChecker.GetBalance, &corev1.GetBalanceRequest{AccountId: account})
	call(t, asChecker.ListTransactions, &corev1.ListTransactionsRequest{AccountId: account})
	// The list of approvals shows the account of a request.
	e.limit(account, "5")
	call(t, asChecker.ListApprovals, &corev1.ListApprovalsRequest{})
	// So does the list of accounts, with what GetAccount shows of each.
	listed := call(t, asChecker.ListAccounts, &corev1.ListAccountsRequest{}).Accounts
	if len(listed) != 1 || listed[0].AccountId != account || len(listed[0].Parties) != 1 || len(listed[0].Identifiers) != 1 {
		t.Errorf("accounts: %v", listed)
	}
	if code := codeOf(e.c.GetAccount, &corev1.GetAccountRequest{AccountId: e.tenant.String()}); code == 0 {
		t.Error("an account that does not exist was found")
	}
	if code := codeOf(e.as(devstack.Outsider).GetAccount, &corev1.GetAccountRequest{AccountId: account}); code == 0 {
		t.Error("the outsider was shown the account")
	}

	type read struct{ Subject, Operation, Account string }
	got := query[read](e, "SELECT subject, operation, account_id::text FROM read_audit ORDER BY operation")
	want := []read{{maker, "GetAccount", account}, {checker, "GetBalance", account}, {checker, "ListAccounts", account}, {checker, "ListApprovals", account}, {checker, "ListTransactions", account}}
	if len(got) != len(want) {
		t.Fatalf("read audit: %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("read audit row %d: %v, want %v", i, got[i], want[i])
		}
	}
}
