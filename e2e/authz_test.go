package e2e

import (
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	coreapp "github.com/raphi011/cbs/core/app"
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
		"SetPartyStatus":        {`{"meta": {"idempotencyKey": "KEY", "issuedAt": "ISSUED"}, "partyId": "p", "kind": "PARTY_KIND_NATURAL", "status": "PARTY_STATUS_VERIFIED"}`, true, false},
		"BlockAccount":          {on + `, "debits": true}`, true, false},
		"UnblockAccount":        {on + `, "debits": true}`, true, false},
		"FreezeAccount":         {on + `}`, true, false},
		"UnfreezeAccount":       {on + `}`, true, false},
		"SetOverdraftLimit":     {on + `, "limit": "10"}`, true, false},
		"PostManualAdjustment":  {on + `, "direction": "DIRECTION_CREDIT", "amount": "1", "reasonCode": "r", "documentRef": "d"}`, true, false},
		"SetPartyRole":          {on + `, "partyId": "q", "role": "PARTY_ROLE_SIGNATORY", "signingClass": "SIGNING_CLASS_A"}`, true, false},
		"SetSigningRule":        {on + `, "clauses": [{"classes": ["SIGNING_CLASS_A"], "signers": 1}]}`, true, false},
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
		{"ResolveIntent", maker, 1}, {"RetireIdentifier", maker, 1}, {"RetryJob", maker, 1}, {"SetAssetStatus", maker, 1}, {"SetCalendarDay", maker, 1}, {"SetHookPolicy", maker, 1}, {"SetOverdraftLimit", maker, 3}, {"SetPartyRole", maker, 1}, {"SetPartyStatus", maker, 2}, {"SetSigningRule", maker, 1}, {"UnblockAccount", maker, 1}, {"UnfreezeAccount", maker, 1},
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

	// The matrix again for staff who have their role and work for no legal
	// entity: refused wherever the request is about an entity or the whole
	// tenant. What is left: the party's status, the reference data, lists
	// that are empty for them, and two commands that name nothing that exists.
	owner, err := pgx.Connect(ctx, coretest.DSN(e.coreDB, "core_owner"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close(ctx) }()
	if _, err := owner.Exec(ctx, "UPDATE staff_roles SET all_entities = false"); err != nil {
		t.Fatal(err)
	}
	open := []string{
		"SetPartyStatus", "ListAccounts", "ListApprovals", "ListStuckIntents", "ListCalendars", "ListEntities", "ListAssets",
		"ListSuspenseItems", "ListHookPolicies", "ListHookDecisions", "RetireIdentifier", "ClearSuspenseItem",
	}
	for name, op := range operations {
		token, want := makerToken, allowed[op.maker && slices.Contains(open, name)]
		if op.checker && !op.maker {
			token, want = checkerToken, allowed[slices.Contains(open, name)]
		}
		if got := status(name, op.request, "Bearer "+token); got != want {
			t.Errorf("%s without an entity: HTTP %d, want %d", name, got, want)
		}
	}
	// The three commands that were not refused, and no other.
	for i, c := range query[command](e, "SELECT command_type, actor, count(*) FROM command_log GROUP BY 1, 2 ORDER BY 1, 2") {
		if slices.Contains([]string{"SetPartyStatus", "RetireIdentifier", "ClearSuspenseItem"}, c.Type) {
			c.N--
		}
		if c != want[i] {
			t.Errorf("command log row %d after the refusals: %v, want %v", i, c, want[i])
		}
	}
}

// Two legal entities in one tenant: staff of one do not see or change the
// accounts of the other, a checker needs the entity as the maker did, and
// what is about the whole tenant needs every entity.
func TestEntityAccess(t *testing.T) {
	e := newEnv(t)
	mainAccount := e.open()
	created := call(t, e.c.CreateEntity, &corev1.CreateEntityRequest{
		Meta: e.meta(), Code: "DE", Name: "DE Bank", Country: "DE", FunctionalCurrency: "EUR", BankCode: "10020030", AccountDigits: 10,
	})
	if got := e.decide(created.ApprovalId); got.RejectionReason != "" {
		t.Fatalf("the entity: %v", got)
	}
	if _, _, _, err := e.core.Dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	if got := call(t, e.c.CopyProduct, &corev1.CopyProductRequest{
		Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, FromEntityCode: coreapp.EntityMain, ToEntityCode: "DE",
	}); got.RejectionReason != "" {
		t.Fatalf("the product: %v", got)
	}
	inDE := func() *corev1.OpenAccountRequest {
		return &corev1.OpenAccountRequest{Meta: e.meta(), ProductCode: coreapp.ProductCurrentAccount, EntityCode: "DE", PartyId: party}
	}
	deAccount := e.approve(call(t, e.c.OpenAccount, inDE()).ApprovalId).AccountId
	deIBAN := e.account(deAccount).Identifiers[0].Value
	if got := e.account(deAccount).EntityCode; got != "DE" {
		t.Errorf("the account's entity: %q", got)
	}
	// Across entities an identifier does not move: an IBAN has its bank's code.
	if got := e.move("iban", deIBAN, mainAccount); got.RejectionReason != "entity_mismatch" {
		t.Errorf("moving an IBAN to another entity: %v", got)
	}

	// The maker works for MAIN, the checker for DE.
	e.setRole(devstack.Maker, e.tenant, "maker", coreapp.EntityMain)
	e.setRole(devstack.Checker, e.tenant, "checker", "DE")
	type n struct{ N int }
	logged := func() int { return query[n](e, "SELECT count(*)::int FROM command_log")[0].N }
	audited := func() int { return query[n](e, "SELECT count(*)::int FROM read_audit")[0].N }
	before, read := logged(), audited()
	limit := func(account string) *corev1.SetOverdraftLimitRequest {
		return &corev1.SetOverdraftLimitRequest{Meta: e.meta(), AccountId: account, Limit: "7"}
	}
	for what, got := range map[string]connect.Code{
		"GetAccount":                codeOf(e.c.GetAccount, &corev1.GetAccountRequest{AccountId: deAccount}),
		"GetBalance":                codeOf(e.c.GetBalance, &corev1.GetBalanceRequest{AccountId: deAccount}),
		"ListTransactions":          codeOf(e.c.ListTransactions, &corev1.ListTransactionsRequest{AccountId: deAccount}),
		"ResolveIdentifier":         codeOf(e.c.ResolveIdentifier, &corev1.ResolveIdentifierRequest{Type: "iban", Value: deIBAN}),
		"ListIdentifierHistory":     codeOf(e.c.ListIdentifierHistory, &corev1.ListIdentifierHistoryRequest{Type: "iban", Value: deIBAN}),
		"ListAccounts of DE":        codeOf(e.c.ListAccounts, &corev1.ListAccountsRequest{EntityCode: "DE"}),
		"ListApprovals of DE":       codeOf(e.c.ListApprovals, &corev1.ListApprovalsRequest{EntityCode: "DE"}),
		"ListFailedJobs":            codeOf(e.c.ListFailedJobs, &corev1.ListFailedJobsRequest{}),
		"PostTransaction":           codeOf(e.c.PostTransaction, e.post(coreapp.TypeDeposit, deAccount, "5")),
		"BlockAccount":              codeOf(e.c.BlockAccount, &corev1.BlockAccountRequest{Meta: e.meta(), AccountId: deAccount, Debits: true}),
		"SetOverdraftLimit":         codeOf(e.c.SetOverdraftLimit, limit(deAccount)),
		"RetireIdentifier":          codeOf(e.c.RetireIdentifier, &corev1.RetireIdentifierRequest{Meta: e.meta(), Type: "iban", Value: deIBAN}),
		"OpenAccount in DE":         codeOf(e.c.OpenAccount, inDE()),
		"CopyProduct from DE":       codeOf(e.c.CopyProduct, &corev1.CopyProductRequest{Meta: e.meta(), ProductCode: "x", FromEntityCode: "DE", ToEntityCode: coreapp.EntityMain}),
		"SetCalendarDay":            codeOf(e.c.SetCalendarDay, &corev1.SetCalendarDayRequest{Meta: e.meta(), CalendarId: mainAccount, Day: "2026-02-02"}),
		"SetHookPolicy":             codeOf(e.c.SetHookPolicy, &corev1.SetHookPolicyRequest{Meta: e.meta(), TypeCode: coreapp.TypeDeposit, Mode: corev1.HookMode_HOOK_MODE_FAIL_OPEN, TimeoutMs: 100}),
		"GetAccount by the checker": codeOf(e.checker.GetAccount, &corev1.GetAccountRequest{AccountId: mainAccount}),
	} {
		if got != connect.CodePermissionDenied {
			t.Errorf("%s of another entity, or of the whole tenant: %v, want permission_denied", what, got)
		}
	}
	if logged() != before || audited() != read {
		t.Errorf("the refusals left %d commands and %d reads", logged()-before, audited()-read)
	}

	// The lists leave the other entity out; one's own entity works as before.
	if got := call(t, e.c.ListAccounts, &corev1.ListAccountsRequest{}).Accounts; len(got) != 1 || got[0].AccountId != mainAccount || got[0].EntityCode != coreapp.EntityMain {
		t.Errorf("the maker's accounts: %v", got)
	}
	if got := call(t, e.checker.ListAccounts, &corev1.ListAccountsRequest{EntityCode: "DE"}).Accounts; len(got) != 1 || got[0].AccountId != deAccount {
		t.Errorf("the checker's accounts: %v", got)
	}
	if got := call(t, e.c.PostTransaction, e.post(coreapp.TypeDeposit, mainAccount, "5")); got.RejectionReason != "" {
		t.Errorf("a deposit in one's own entity: %v", got)
	}

	// An approval is of its account's entity: the checker of DE neither sees
	// nor decides one of MAIN.
	pending := func(c corev1connect.CoreServiceClient) []string {
		t.Helper()
		var ids []string
		for _, a := range call(t, c.ListApprovals, &corev1.ListApprovalsRequest{}).Approvals {
			ids = append(ids, a.ApprovalId+" "+a.EntityCode)
		}
		return ids
	}
	ofMain := call(t, e.c.SetOverdraftLimit, limit(mainAccount)).ApprovalId
	if got := pending(e.c); !slices.Equal(got, []string{ofMain + " MAIN"}) {
		t.Errorf("the maker's approvals: %v", got)
	}
	if got := pending(e.checker); len(got) != 0 {
		t.Errorf("the approvals of a checker of another entity: %v", got)
	}
	for what, got := range map[string]connect.Code{
		"Approve": codeOf(e.checker.Approve, &corev1.ApproveRequest{Meta: e.meta(), ApprovalId: ofMain}),
		"Reject":  codeOf(e.checker.Reject, &corev1.RejectRequest{Meta: e.meta(), ApprovalId: ofMain}),
	} {
		if got != connect.CodePermissionDenied {
			t.Errorf("%s by a checker of another entity: %v", what, got)
		}
	}
	e.setRole(devstack.Checker, e.tenant, "checker", coreapp.EntityMain, "DE")
	if got := e.decide(ofMain); got.RejectionReason != "" {
		t.Errorf("the approval by a checker of the entity: %v", got)
	}

	// The whole tenant needs every entity: the two there are today are not
	// the one of tomorrow.
	policy := func() *corev1.SetHookPolicyRequest {
		return &corev1.SetHookPolicyRequest{Meta: e.meta(), TypeCode: coreapp.TypeDeposit, Mode: corev1.HookMode_HOOK_MODE_FAIL_OPEN, TimeoutMs: 100}
	}
	e.setRole(devstack.Maker, e.tenant, "maker", coreapp.EntityMain, "DE")
	if got := codeOf(e.c.SetHookPolicy, policy()); got != connect.CodePermissionDenied {
		t.Errorf("a tenant-wide command with both entities by name: %v", got)
	}
	e.setRole(devstack.Maker, e.tenant, "maker")
	tenantWide := call(t, e.c.SetHookPolicy, policy()).ApprovalId
	if got := pending(e.c); !slices.Equal(got, []string{tenantWide + " "}) {
		t.Errorf("the approvals of a maker of every entity: %v", got)
	}
	if got := pending(e.checker); len(got) != 0 {
		t.Errorf("a tenant-wide approval shown to a checker of two entities: %v", got)
	}
	if got := codeOf(e.checker.Approve, &corev1.ApproveRequest{Meta: e.meta(), ApprovalId: tenantWide}); got != connect.CodePermissionDenied {
		t.Errorf("a tenant-wide approval by a checker of two entities: %v", got)
	}
	e.setRole(devstack.Checker, e.tenant, "checker")
	if got := e.decide(tenantWide); got.RejectionReason != "" {
		t.Errorf("the tenant-wide approval by a checker of every entity: %v", got)
	}
	e.wantBooked(deAccount, "0") // nothing of the refused commands was booked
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
