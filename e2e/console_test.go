package e2e

import (
	"context"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	consoleapp "github.com/raphi011/cbs/console/app"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
)

// console is a browser at a console that runs against the env's Core.
type console struct {
	*env
	url  string
	http *http.Client // keeps the cookies, follows redirects
}

func newConsole(t *testing.T, configure ...func(*coreapp.Config)) *console {
	t.Helper()
	e := newEnv(t, configure...)
	// Dex sends the browser back to one address, where `make run` listens.
	// The test's console has that address as its URL and listens elsewhere;
	// the test's browser knows where.
	a, err := consoleapp.New(ctx, consoleapp.Config{
		Addr: "127.0.0.1:0", CoreURL: "http://" + e.core.Addr(), URL: "http://" + devstack.ConsoleAddr,
		Issuer: devstack.Issuer, ClientID: devstack.ClientID, ClientSecret: devstack.ClientSecret, Clock: e.clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == devstack.ConsoleAddr {
			addr = a.Addr()
		}
		return new(net.Dialer).DialContext(ctx, network, addr)
	}
	run, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- a.Run(run) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("console: %v", err)
		}
	})
	jar, _ := cookiejar.New(nil)
	c := &console{env: e, url: "http://" + devstack.ConsoleAddr, http: &http.Client{Jar: jar, Transport: &http.Transport{DialContext: dial}}}
	c.signIn(devstack.Maker)
	return c
}

// browser is another browser at the same console, signed in as email.
func (c *console) browser(email string) *console {
	c.t.Helper()
	jar, _ := cookiejar.New(nil)
	other := &console{env: c.env, url: c.url, http: &http.Client{Jar: jar, Transport: c.http.Transport}}
	other.signIn(email)
	return other
}

// approveNext is the checker approving the oldest request on the approvals
// page; it returns the page that follows.
func (c *console) approveNext() string {
	c.t.Helper()
	_, _, list := c.send("/approvals", nil)
	all := approvalForm.FindAllStringSubmatch(list, -1)
	if len(all) == 0 {
		c.t.Fatalf("no approval on the page:\n%s", list)
	}
	status, _, page := c.send("/approvals/"+all[len(all)-1][1], url.Values{"key": {c.meta().IdempotencyKey}, "decision": {"approve"}})
	if status != http.StatusOK || !strings.Contains(page, "Approved.") {
		c.t.Fatalf("approve: status %d:\n%s", status, page)
	}
	return page
}

var loginForm = regexp.MustCompile(`<form method="post" action="([^"]+)"`)

// signIn opens the console, which sends the browser to Dex, and fills in
// Dex's form. It ends on the console's start page.
func (c *console) signIn(email string) {
	c.t.Helper()
	status, at, page := c.send("/", nil)
	if status != http.StatusOK || !strings.HasPrefix(at, "/dex/") {
		c.t.Fatalf("not sent to sign in: status %d at %s", status, at)
	}
	action := html.UnescapeString(c.field(loginForm, page))
	resp, err := c.http.PostForm(strings.TrimSuffix(devstack.Issuer, "/dex")+action, url.Values{"login": {email}, "password": {devstack.Password}})
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || resp.Request.URL.Host != devstack.ConsoleAddr || resp.Request.URL.Path != "/" || !strings.Contains(string(body), email) {
		c.t.Fatalf("sign-in as %s ended with status %d at %s:\n%s", email, resp.StatusCode, resp.Request.URL, body)
	}
}

func (c *console) signOut() {
	c.t.Helper()
	if status, _, page := c.send("/logout", url.Values{}); status != http.StatusOK || !strings.Contains(page, "You are signed out") {
		c.t.Fatalf("sign out: status %d:\n%s", status, page)
	}
}

// send requests a page, with a form if there is one, and returns the status,
// the path it ended at after redirects, and the page.
func (c *console) send(path string, form url.Values, header ...string) (status int, at, page string) {
	c.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.url+path, nil)
	if form != nil {
		req, _ = http.NewRequest(http.MethodPost, c.url+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatal(err)
	}
	return resp.StatusCode, resp.Request.URL.Path, string(body)
}

var (
	keyField     = regexp.MustCompile(`name="key" value="([^"]+)"`)
	approvalForm = regexp.MustCompile(`action="/approvals/([0-9a-f-]{36})"[^>]*>\s*<input type="hidden" name="key" value="[^"]+"/?>\s*<button name="decision" value="approve"`)
	accountLink  = regexp.MustCompile(`href="/accounts/([0-9a-f-]{36})"`)
	bookedTxn    = regexp.MustCompile(`transaction ([0-9a-f-]{36})`)
)

// field is the first submatch of re in the page.
func (c *console) field(re *regexp.Regexp, page string) string {
	c.t.Helper()
	m := re.FindStringSubmatch(page)
	if m == nil {
		c.t.Fatalf("no %s in the page:\n%s", re, page)
	}
	return m[1]
}

func posting(key, typeCode, amount string) url.Values {
	return url.Values{"key": {key}, "type_code": {typeCode}, "amount": {amount}}
}

func TestConsole(t *testing.T) {
	c := newConsole(t)

	// Open: the form asks for an account, and sent twice it asks once.
	c.verify(party)
	_, _, home := c.send("/", nil)
	open := url.Values{"key": {c.field(keyField, home)}, "party_id": {party}, "product_code": {coreapp.ProductCurrentAccount}, "entity_code": {coreapp.EntityMain}}
	status, at, page := c.send("/accounts", open)
	if status != http.StatusOK || at != "/approvals" || !strings.Contains(page, "open a current_account of MAIN for party "+party) {
		t.Fatalf("open: status %d at %s:\n%s", status, at, page)
	}
	approval := c.field(approvalForm, page)
	if _, _, again := c.send("/accounts", open); len(approvalForm.FindAllString(again, -1)) != 1 || c.field(approvalForm, again) != approval {
		t.Errorf("the open form sent twice:\n%s", again)
	}
	// The maker cannot approve it. The checker, at a browser of their own,
	// does, and is shown the account.
	decide := url.Values{"key": {c.meta().IdempotencyKey}, "decision": {"approve"}}
	if status, _, page := c.send("/approvals/"+approval, decide); status != http.StatusForbidden || !strings.Contains(page, "Not allowed") {
		t.Errorf("the maker approving: status %d:\n%s", status, page)
	}
	account := c.field(accountLink, c.browser(devstack.Checker).approveNext())
	at = "/accounts/" + account
	status, _, page = c.send(at, nil)
	if status != http.StatusOK || !strings.Contains(page, "<dd>active</dd>") || !strings.Contains(page, `id="booked">0.00<`) {
		t.Fatalf("the opened account: status %d:\n%s", status, page)
	}
	if _, _, list := c.send("/approvals", nil); !strings.Contains(list, "Nothing waits") {
		t.Errorf("approvals after the approval:\n%s", list)
	}
	// The start page lists it and suggests its owner to the forms.
	if _, _, start := c.send("/", nil); !strings.Contains(start, `href="`+at+`"`) || !strings.Contains(start, `<option value="`+party+`">`) {
		t.Errorf("the start page:\n%s", start)
	}
	if _, found, _ := c.send("/accounts?id=+"+account, nil); found != at {
		t.Errorf("find: at %s, want %s", found, at)
	}

	// Deposit: the form sent twice books once, and shows the same outcome.
	key := c.field(keyField, page)
	status, _, page = c.send(at, posting(key, "DEPOSIT", "10.00"))
	deposit := c.field(bookedTxn, page)
	if status != http.StatusOK || !strings.Contains(page, `id="booked">10.00<`) || c.field(keyField, page) == key {
		t.Errorf("deposit: status %d:\n%s", status, page)
	}
	if _, _, again := c.send(at, posting(key, "DEPOSIT", "10.00")); c.field(bookedTxn, again) != deposit {
		t.Errorf("the deposit form sent twice:\n%s", again)
	}
	if entries := c.entries(account); len(entries) != 1 || entries[0].TransactionId != deposit ||
		entries[0].Direction != corev1.Direction_DIRECTION_CREDIT || entries[0].Amount != "1000" || entries[0].BalanceAfter != "1000" {
		t.Fatalf("entries after the deposit sent twice: %v", entries)
	}

	// The signed-in user is the actor of the command.
	_, _, page = c.send(at, posting(c.field(keyField, page), "WITHDRAWAL", "3"))
	withdrawal := c.field(bookedTxn, page)
	_, maker := signIn(t, devstack.Maker)
	if got := call(t, c.ledger.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: withdrawal}).Actor; got != maker {
		t.Errorf("actor of the withdrawal: %q, want the maker's subject %q", got, maker)
	}

	// A rejection is an outcome on the page, and books nothing.
	status, _, page = c.send(at, posting(c.field(keyField, page), "WITHDRAWAL", "7.01"))
	if status != http.StatusOK || !strings.Contains(page, "Rejected: insufficient_funds") || !strings.Contains(page, `id="available">7.00<`) {
		t.Errorf("overdraw: status %d:\n%s", status, page)
	}
	// A request Core refuses keeps its key and what was typed.
	key = c.field(keyField, page)
	status, _, page = c.send(at, posting(key, "WITHDRAWAL", "1.555"))
	if status != http.StatusUnprocessableEntity || c.field(keyField, page) != key || !strings.Contains(page, `value="1.555"`) {
		t.Errorf("amount 1.555: status %d:\n%s", status, page)
	}
	// A form posted by a page of another site is refused.
	if status, _, _ := c.send(at, posting(key, "DEPOSIT", "5"), "Sec-Fetch-Site", "cross-site"); status != http.StatusForbidden {
		t.Errorf("cross-site post: status %d", status)
	}

	entries := c.entries(account)
	if len(entries) != 2 || entries[0].TransactionId != withdrawal || entries[0].Direction != corev1.Direction_DIRECTION_DEBIT ||
		entries[0].Amount != "300" || entries[0].BalanceAfter != "700" || entries[1].TransactionId != deposit {
		t.Errorf("entries: %v", entries)
	}
	// The page lists them, newest first.
	_, _, page = c.send(at, nil)
	if w, d := strings.Index(page, withdrawal), strings.Index(page, deposit); w < 0 || d < w || !strings.Contains(page, `id="booked">7.00<`) {
		t.Errorf("account page:\n%s", page)
	}

	for path, want := range map[string]int{"/accounts/" + id.New(clock.System{}).String(): http.StatusNotFound, "/accounts/nonsense": http.StatusUnprocessableEntity} {
		if status, _, page := c.send(path, nil); status != want || !strings.Contains(page, `class="failed"`) {
			t.Errorf("%s: status %d, want %d:\n%s", path, status, want, page)
		}
	}

	// A callback that no sign-in of this browser asked for is refused.
	if status, _, _ := c.send("/callback?code=x&state=y", nil); status != http.StatusBadRequest {
		t.Errorf("a callback out of nowhere: status %d", status)
	}
	// Signed out, every page leads to the sign-in, and a form sent by htmx
	// is answered with where to go; nothing is posted.
	c.signOut()
	if _, at, _ := c.send(at, nil); !strings.HasPrefix(at, "/dex/") {
		t.Errorf("signed out, the account page is at %s", at)
	}
	req, _ := http.NewRequest(http.MethodPost, c.url+at, strings.NewReader(posting(key, "DEPOSIT", "7").Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("HX-Redirect") != "/login" {
		t.Errorf("signed out, a form sent by htmx: status %d, HX-Redirect %q", resp.StatusCode, resp.Header.Get("HX-Redirect"))
	}
	// A cookie that is not a token of the issuer is no session.
	u, _ := url.Parse(c.url)
	c.http.Jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "a.b.c", Path: "/"}})
	if _, at, _ := c.send("/", nil); !strings.HasPrefix(at, "/dex/") {
		t.Errorf("with a made-up session cookie the start page is at %s", at)
	}

	// The checker sees the account and may not post; Core says so and the
	// page shows it. Someone without a role sees nothing.
	c.signIn(devstack.Checker)
	status, _, page = c.send(at, nil)
	if status != http.StatusOK || !strings.Contains(page, devstack.Checker) || !strings.Contains(page, `id="booked">7.00<`) {
		t.Errorf("the checker's account page: status %d:\n%s", status, page)
	}
	if status, _, page := c.send(at, posting(c.field(keyField, page), "DEPOSIT", "9")); status != http.StatusForbidden || !strings.Contains(page, "Not allowed") {
		t.Errorf("the checker posting: status %d:\n%s", status, page)
	}
	c.signOut()
	c.signIn(devstack.Outsider)
	if status, _, page := c.send(at, nil); status != http.StatusForbidden || strings.Contains(page, `id="booked"`) {
		t.Errorf("the outsider's account page: status %d:\n%s", status, page)
	}
	if n := len(c.entries(account)); n != 2 {
		t.Errorf("%d entries at the end, want 2", n)
	}
}

// The callback of one browser's sign-in does not sign in another browser:
// the state in the address must be the one in that browser's cookie.
func TestConsoleCallbackOfAnotherBrowser(t *testing.T) {
	c := newConsole(t)
	c.signOut()

	// The maker signs in at Dex, and the redirect back is not followed.
	_, _, page := c.send("/", nil)
	c.http.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
		if req.URL.Path == "/callback" {
			return http.ErrUseLastResponse
		}
		return nil
	}
	action := html.UnescapeString(c.field(loginForm, page))
	resp, err := c.http.PostForm(strings.TrimSuffix(devstack.Issuer, "/dex")+action, url.Values{"login": {devstack.Maker}, "password": {devstack.Password}})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	callback, err := resp.Location()
	if err != nil || callback.Path != "/callback" {
		t.Fatalf("Dex answered %d, location %v (%v)", resp.StatusCode, callback, err)
	}
	c.http.CheckRedirect = nil

	// Another browser, with a sign-in of its own under way, opens it.
	jar, _ := cookiejar.New(nil)
	other := &console{env: c.env, url: c.url, http: &http.Client{Jar: jar, Transport: c.http.Transport}}
	other.send("/", nil)
	if status, _, _ := other.send(callback.RequestURI(), nil); status != http.StatusBadRequest {
		t.Errorf("another browser opening the callback: status %d", status)
	}
	if _, at, _ := other.send("/", nil); !strings.HasPrefix(at, "/dex/") {
		t.Errorf("the other browser is signed in: the start page is at %s", at)
	}
	// It was a good callback: the browser it belongs to is signed in by it.
	if status, at, page := c.send(callback.RequestURI(), nil); status != http.StatusOK || at != "/" || !strings.Contains(page, devstack.Maker) {
		t.Errorf("the maker's own callback: status %d at %s", status, at)
	}
}

// The life of an account from the console: every screen of the chunk, the
// maker asking and the checker approving at a browser of their own.
func TestConsoleLifecycle(t *testing.T) {
	c := newConsole(t)
	checker := c.browser(devstack.Checker)
	account := c.open()
	at := "/accounts/" + account
	// do sends one of the account page's forms and returns the status and
	// the page.
	do := func(action string, fields ...string) (int, string) {
		t.Helper()
		form := url.Values{"key": {c.meta().IdempotencyKey}}
		for i := 0; i+1 < len(fields); i += 2 {
			form.Set(fields[i], fields[i+1])
		}
		status, _, page := c.send(at+"/"+action, form)
		return status, page
	}
	want := func(what string, status int, page string, texts ...string) {
		t.Helper()
		for _, text := range texts {
			if status != http.StatusOK || !strings.Contains(page, text) {
				t.Fatalf("%s: status %d, no %q in the page:\n%s", what, status, text, page)
			}
		}
	}
	const requested = "waits for a checker"

	_, _, page := c.send(at, posting(c.meta().IdempotencyKey, "DEPOSIT", "10.00"))
	want("deposit", http.StatusOK, page, `id="booked">10.00<`, `id="blocked">no<`, party, "owner, natural, verified")

	// Block at once; unblock through the checker.
	status, page := do("block", "debits", "1")
	want("block", status, page, "Done: block", `id="blocked">debits<`)
	_, _, page = c.send(at, posting(c.meta().IdempotencyKey, "WITHDRAWAL", "1"))
	want("withdrawal while blocked", http.StatusOK, page, "Rejected: debits_blocked")
	status, page = do("unblock", "debits", "1")
	want("unblock", status, page, requested, `id="blocked">debits<`)
	_, _, list := checker.send("/approvals", nil)
	want("the checker's list", http.StatusOK, list, "lift the block on debits", account)
	checker.approveNext()
	_, _, page = c.send(at, nil)
	want("after the unblock", http.StatusOK, page, `id="blocked">no<`)

	// Freeze and unfreeze, each through the checker.
	status, page = do("freeze", "authority_ref", "order 7")
	want("freeze", status, page, requested, `id="blocked">no<`)
	_, _, list = checker.send("/approvals", nil)
	want("the checker's list", http.StatusOK, list, "freeze the account, authority reference order 7", account)
	checker.approveNext()
	_, _, page = c.send(at, nil)
	want("frozen", http.StatusOK, page, `id="blocked">frozen<`, `id="available">0.00<`)
	status, page = do("unfreeze")
	want("unfreeze", status, page, requested, `id="blocked">frozen<`)
	_, _, list = checker.send("/approvals", nil)
	want("the checker's list", http.StatusOK, list, "lift the freeze", account)
	checker.approveNext()
	_, _, page = c.send(at, nil)
	want("after the unfreeze", http.StatusOK, page, `id="blocked">no<`, `id="available">10.00<`)

	// Overdraft limit: one request rejected, one approved.
	status, page = do("limit", "limit", "9")
	want("limit", status, page, requested)
	_, _, list = checker.send("/approvals", nil)
	want("the checker's list", http.StatusOK, list, "overdraft limit 9.00 EUR")
	_, _, page = checker.send("/approvals/"+checker.field(approvalForm, list), url.Values{"key": {c.meta().IdempotencyKey}, "decision": {"reject"}})
	want("reject", http.StatusOK, page, "Rejected the request.", "Nothing waits")
	if got := c.balance(account).CreditLimit; got != "0" {
		t.Errorf("credit limit after the rejected request: %s", got)
	}
	do("limit", "limit", "5.00")
	checker.approveNext()
	if got := c.balance(account).CreditLimit; got != "500" {
		t.Errorf("credit limit: %s", got)
	}
	if status, page := do("limit", "limit", "-1"); status != http.StatusUnprocessableEntity || !strings.Contains(page, `class="failed"`) {
		t.Errorf("limit -1: status %d:\n%s", status, page)
	}

	// Manual adjustment.
	status, page = do("adjust", "direction", "DIRECTION_CREDIT", "amount", "2.50", "reason_code", "ERR-1", "document_ref", "doc 9")
	want("adjust", status, page, requested, `id="booked">10.00<`)
	_, _, list = checker.send("/approvals", nil)
	want("the checker's list", http.StatusOK, list, "adjustment: credit 2.50 EUR, reason ERR-1, document doc 9")
	checker.approveNext()
	c.wantEntries(account, credit, "1000", credit, "250")

	// Party role.
	status, page = do("party", "party_id", "p9", "role", "PARTY_ROLE_JOINT_HOLDER")
	want("an unknown party", status, page, "Rejected: party_not_found")
	_, _, home := c.send("/parties", url.Values{"key": {c.meta().IdempotencyKey}, "party_id": {"p9"}, "kind": {"natural"}, "status": {"unverified"}})
	want("party", http.StatusOK, home, "Party p9, a natural person, is unverified.")
	status, page = do("party", "party_id", "p9", "role", "PARTY_ROLE_JOINT_HOLDER")
	want("party", status, page, requested)
	_, _, list = checker.send("/approvals", nil)
	want("the checker's list", http.StatusOK, list, "party p9 as joint holder")
	checker.approveNext()
	_, _, page = c.send(at, nil)
	want("parties", http.StatusOK, page, "joint holder, natural, unverified")
	// The signing rule: the holder signs as B, then the two sign together above an amount.
	status, page = do("rule", "rule", "2 of A")
	want("a rule nobody can fulfil", status, page, "Rejected: signing_rule_unsatisfiable")
	status, page = do("party", "party_id", "p9", "role", "PARTY_ROLE_JOINT_HOLDER", "signing_class", "B")
	want("a class", status, page, requested)
	_, _, list = checker.send("/approvals", nil)
	want("the checker's list", http.StatusOK, list, "party p9 as joint holder, signs as B")
	checker.approveNext()
	status, page = do("rule", "rule", "1 of A up to 50.00; 2 of A B")
	want("rule", status, page, requested, `id="signing">1 of A, version 1<`)
	_, _, list = checker.send("/approvals", nil)
	want("the checker's list", http.StatusOK, list, "signing rule 1 of A up to 50.00 EUR; 2 of A B")
	checker.approveNext()
	_, _, page = c.send(at, nil)
	want("the rule", http.StatusOK, page, `id="signing">1 of A up to 50.00 EUR; 2 of A B, version 2<`, "joint holder, natural, unverified, signs as B", "owner, natural, verified, signs as A")
	status, page = do("party", "party_id", "nobody", "role", "remove")
	want("remove nobody", status, page, "Rejected: party_role_not_found")
	_, _, home = c.send("/parties", url.Values{"key": {c.meta().IdempotencyKey}, "party_id": {"p9"}, "kind": {"legal"}, "status": {"verified"}})
	want("another kind", http.StatusOK, home, "Not set: party_kind_fixed")
	_, _, home = c.send("/parties", url.Values{"key": {c.meta().IdempotencyKey}, "party_id": {"p9"}, "kind": {"natural"}, "status": {"verified"}})
	want("party status", http.StatusOK, home, "Party p9, a natural person, is verified.")
	_, _, page = c.send(at, nil)
	want("parties", http.StatusOK, page, "joint holder, natural, verified")

	// Closure.
	status, page = do("complete")
	want("complete before closure", status, page, "Rejected: account_not_closing")
	status, page = do("close")
	want("close", status, page, requested, "<dd>active</dd>")
	_, _, list = checker.send("/approvals", nil)
	want("the checker's list", http.StatusOK, list, "close the account")
	checker.approveNext()
	status, page = do("complete")
	want("complete with a balance", status, page, "Rejected: balance_not_zero", "<dd>closing</dd>")
	do("adjust", "direction", "DIRECTION_DEBIT", "amount", "12.50", "reason_code", "PAYOUT", "document_ref", "doc 10")
	checker.approveNext()
	status, page = do("complete")
	want("complete", status, page, "Done: complete", "<dd>closed</dd>", `id="booked">0.00<`)
	c.wantEntries(account, credit, "1000", credit, "250", debit, "1250")

	// The checker enters nothing, and there is no other action.
	if status, _, page := checker.send(at+"/block", url.Values{"key": {c.meta().IdempotencyKey}, "debits": {"1"}}); status != http.StatusForbidden || !strings.Contains(page, "Not allowed") {
		t.Errorf("the checker blocking: status %d:\n%s", status, page)
	}
	if status, _ := do("nonsense"); status != http.StatusNotFound {
		t.Errorf("an unknown action: status %d", status)
	}
}

// The account page shows the fees and charges the next one.
func TestConsoleFees(t *testing.T) {
	c := newConsole(t)
	c.feeTenant("500", "overdraw")
	account := c.open()
	at := "/accounts/" + account
	fee := func() (int, string) {
		t.Helper()
		status, _, page := c.send(at+"/fee", url.Values{"key": {c.meta().IdempotencyKey}})
		return status, page
	}
	if status, page := fee(); status != http.StatusOK || !strings.Contains(page, "Rejected: nothing_due") || !strings.Contains(page, `class="failed"`) {
		t.Errorf("a fee in the first month: status %d:\n%s", status, page)
	}
	// The twelve business dates up to 2026-02-02 are closed, and the fee of
	// January is left to the page.
	c.at("2026-02-02T12:00:00Z")
	for range 12 {
		if _, fees, _, err := c.core.Dispatch(ctx); err != nil || fees != 0 {
			t.Fatalf("closing the days: %d fees (%v)", fees, err)
		}
	}
	status, page := fee()
	for _, text := range []string{"Done: fee", "<td>2026-01</td>", "17 of 31", `<td class="num">2.74</td>`, `id="booked">-2.74<`} {
		if status != http.StatusOK || !strings.Contains(page, text) {
			t.Fatalf("the fee of January: status %d, no %q in the page:\n%s", status, text, page)
		}
	}
	c.wantEntries(account, debit, "274")
	// A checker sees the fees and charges none.
	checker := c.browser(devstack.Checker)
	if status, _, page := checker.send(at, nil); status != http.StatusOK || !strings.Contains(page, "17 of 31") {
		t.Errorf("the checker's page: status %d", status)
	}
	if status, _, _ := checker.send(at+"/fee", url.Values{"key": {c.meta().IdempotencyKey}}); status != http.StatusForbidden {
		t.Errorf("the checker charging a fee: status %d", status)
	}
}

// The operations page: the day-close status with a holiday set, a stuck
// intent resolved, a failed job run again.
func TestConsoleOperations(t *testing.T) {
	c := newConsole(t, fast)
	account := c.open()
	cal := c.calendar()
	want := func(what string, status int, page string, texts ...string) {
		t.Helper()
		for _, text := range texts {
			if status != http.StatusOK || !strings.Contains(page, text) {
				t.Fatalf("%s: status %d, no %q in the page:\n%s", what, status, text, page)
			}
		}
	}
	form := func(fields ...string) url.Values {
		v := url.Values{"key": {c.meta().IdempotencyKey}}
		for i := 0; i+1 < len(fields); i += 2 {
			v.Set(fields[i], fields[i+1])
		}
		return v
	}

	status, _, page := c.send("/operations", nil)
	want("the page", status, page, cal.CalendarId, "2026-01-15", "24:00 UTC", "Mon Tue Wed Thu Fri", "No stuck intents.", "No failed jobs.")
	if strings.Contains(page, "overdue") {
		t.Errorf("overdue before the cut-off:\n%s", page)
	}
	status, _, page = c.send("/operations/calendars/"+cal.CalendarId, form("day", "2026-01-16", "business", "no"))
	want("a holiday", status, page, "Done: 2026-01-16 is not a business day.")
	status, _, page = c.send("/operations/calendars/"+cal.CalendarId, form("day", "2026-01-15", "business", "yes"))
	want("a day that is not ahead", status, page, "Not done: day_not_after_business_date", `class="failed"`)
	if status, _, page := c.send("/operations/calendars/"+cal.CalendarId, form("day", "tomorrow")); status != http.StatusUnprocessableEntity || !strings.Contains(page, `class="failed"`) {
		t.Errorf("a malformed day: status %d:\n%s", status, page)
	}
	if status, _, _ := c.send("/operations/nothing/1", form()); status != http.StatusNotFound {
		t.Errorf("an unknown form: status %d", status)
	}

	// A stuck intent, resolved from the page.
	c.link.fault.Store(loseRequest)
	if code := codeOf(c.c.PostTransaction, c.post("DEPOSIT", account, "5")); code == 0 {
		t.Fatal("deposit with the fault was answered")
	}
	in := c.stick()
	_, _, page = c.send("/operations", nil)
	want("the queue", http.StatusOK, page, in.IntentId, "PostTransaction", `href="/accounts/`+account+`"`, "Resolve")
	// Core cannot ask the Ledger: the form comes back with its key.
	resolve := form()
	status, _, page = c.send("/operations/intents/"+in.IntentId, resolve)
	if status != http.StatusBadGateway || !strings.Contains(page, resolve.Get("key")) {
		t.Errorf("resolve without the Ledger: status %d:\n%s", status, page)
	}
	c.link.fault.Store("")
	status, _, page = c.send("/operations/intents/"+in.IntentId, resolve)
	want("resolve", status, page, "Failed: the Ledger never executed the command", "No stuck intents.")
	status, _, page = c.send("/operations/intents/"+in.IntentId, form())
	want("resolve again", status, page, "Not done: intent_not_stuck")
	c.wantEntries(account)

	// A failed day close, run again from the page.
	c.link.fault.Store(loseRequest)
	c.at("2026-01-16T00:00:00Z")
	var jobs []*corev1.FailedJob
	eventually(t, "a failed job", func() bool {
		jobs = call(t, c.c.ListFailedJobs, &corev1.ListFailedJobsRequest{}).Jobs
		return len(jobs) == 1
	})
	c.link.fault.Store("")
	_, _, page = c.send("/operations", nil)
	want("the failed job", http.StatusOK, page, "close 2026-01-15 of calendar "+cal.CalendarId, "Run again", "overdue")
	// A checker reads the page and repairs nothing.
	checker := c.browser(devstack.Checker)
	job := "/operations/jobs/" + strconv.FormatInt(jobs[0].JobId, 10)
	if status, _, page := checker.send("/operations", nil); status != http.StatusOK || !strings.Contains(page, "Run again") {
		t.Errorf("the checker's page: status %d", status)
	}
	if status, _, _ := checker.send(job, form()); status != http.StatusForbidden {
		t.Errorf("the checker running a job again: status %d", status)
	}
	status, _, page = c.send(job, form())
	want("run again", status, page, "The job runs again.")
	// Friday is the holiday set above: the books are on Monday.
	eventually(t, "closed 2026-01-15", func() bool { return c.calendar().CurrentBusinessDate == "2026-01-19" })
	_, _, page = c.send("/operations", nil)
	want("after the repair", http.StatusOK, page, "2026-01-19", "No failed jobs.")
}

// The entities page: a second entity from the request to an opening form
// that offers it.
func TestConsoleEntities(t *testing.T) {
	c := newConsole(t)
	if _, _, page := c.send("/entities", nil); !strings.Contains(page, "<td>MAIN</td>") || !strings.Contains(page, "99999") {
		t.Fatalf("the entities page:\n%s", page)
	}
	entity := func(code string) url.Values {
		return url.Values{
			"key": {c.meta().IdempotencyKey}, "code": {code}, "name": {"DE Bank"}, "country": {"DE"},
			"functional_currency": {"EUR"}, "bank_code": {"10020030"}, "account_digits": {"10"},
		}
	}
	if _, _, page := c.send("/entities", entity(coreapp.EntityMain)); !strings.Contains(page, "Not created: entity_code_exists") {
		t.Errorf("a code that is taken:\n%s", page)
	}
	bad := entity("DE")
	bad.Set("account_digits", "many")
	if status, _, page := c.send("/entities", bad); status != http.StatusUnprocessableEntity || !strings.Contains(page, "account_digits") {
		t.Errorf("digits that are no number: status %d:\n%s", status, page)
	}
	status, at, page := c.send("/entities", entity("DE"))
	if status != http.StatusOK || at != "/approvals" ||
		!strings.Contains(page, "create the entity DE: DE Bank, DE, functional currency EUR, bank code 10020030, 10 digits") {
		t.Fatalf("the request: status %d at %s:\n%s", status, at, page)
	}
	c.browser(devstack.Checker).approveNext()
	copyProduct := func() string {
		_, _, page := c.send("/entities/products", url.Values{
			"key": {c.meta().IdempotencyKey}, "product_code": {coreapp.ProductCurrentAccount}, "from_entity_code": {coreapp.EntityMain}, "to_entity_code": {"DE"},
		})
		return page
	}
	if page := copyProduct(); !strings.Contains(page, "Not copied: entity_not_active") || !strings.Contains(page, "<td>creating</td>") {
		t.Errorf("a copy before the internal accounts are open:\n%s", page)
	}
	if _, _, home := c.send("/", nil); strings.Contains(home, "<option>DE</option>") {
		t.Errorf("the opening form offers an entity that is creating:\n%s", home)
	}
	if _, _, _, err := c.core.Dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	if page := copyProduct(); !strings.Contains(page, "Product copied.") {
		t.Errorf("the copy:\n%s", page)
	}
	c.verify(party)
	_, _, home := c.send("/", nil)
	if !strings.Contains(home, "<option>DE</option>") {
		t.Fatalf("the opening form does not offer the entity:\n%s", home)
	}
	_, at, page = c.send("/accounts", url.Values{"key": {c.field(keyField, home)}, "party_id": {party}, "product_code": {coreapp.ProductCurrentAccount}, "entity_code": {"DE"}})
	if at != "/approvals" || !strings.Contains(page, "open a current_account of DE for party "+party) {
		t.Errorf("an opening in the new entity: at %s:\n%s", at, page)
	}
}

// The suspense queue: staff see the open items and ask to apply one to an
// account or to send it back; the approvals page says which.
func TestConsoleSuspense(t *testing.T) {
	c := newConsole(t)
	account := c.open()
	if _, _, page := c.send("/suspense", nil); !strings.Contains(page, "No open items.") {
		t.Fatalf("the empty queue:\n%s", page)
	}
	rail := c.service("gateway")
	first := c.suspend(rail, corev1.SuspenseReason_SUSPENSE_REASON_UNKNOWN_ACCOUNT, "50", "E2E-1")
	second := c.suspend(rail, corev1.SuspenseReason_SUSPENSE_REASON_CLOSED_ACCOUNT, "20", "E2E-2")
	_, _, page := c.send("/suspense", nil)
	for _, want := range []string{"unknown account", "closed account", "E2E-1", "Ada Payer", "AT000000000000000000", first.ItemId, second.ItemId} {
		if !strings.Contains(page, want) {
			t.Errorf("the queue lacks %q:\n%s", want, page)
		}
	}
	clear := func(item, resolution, to string) (string, string) {
		_, at, page := c.send("/suspense/"+item, url.Values{"key": {c.meta().IdempotencyKey}, "resolution": {resolution}, "account_id": {to}})
		return at, page
	}
	if _, page := clear(first.ItemId, "apply", first.ItemId); !strings.Contains(page, "Not asked for: account_not_found") {
		t.Errorf("an account that does not exist:\n%s", page)
	}
	// "apply, frozen" asks Core for the frozen resolution, which only a screening item has.
	if _, page := clear(first.ItemId, "freeze", account); !strings.Contains(page, "Not asked for: suspense_item_not_screening") {
		t.Errorf("an item that is no screening case, frozen:\n%s", page)
	}
	if at, page := clear(first.ItemId, "apply", " "+account+" "); at != "/approvals" || !strings.Contains(page, "apply suspense item "+first.ItemId+" to this account") {
		t.Errorf("the request to apply: at %s:\n%s", at, page)
	}
	checker := c.browser(devstack.Checker)
	checker.approveNext()
	c.wantBooked(account, "50")
	if at, page := clear(second.ItemId, "return", ""); at != "/approvals" || !strings.Contains(page, "send suspense item "+second.ItemId+" back") {
		t.Errorf("the request to send back: at %s:\n%s", at, page)
	}
	checker.approveNext()
	if _, _, page := c.send("/suspense", nil); !strings.Contains(page, "No open items.") {
		t.Errorf("the queue after both were cleared:\n%s", page)
	}
}

// The hooks page: staff ask for a type code's hook, a checker approves it,
// and the page shows the policy and what the hook decided.
func TestConsoleHooks(t *testing.T) {
	h := &hook{answer: veto}
	c := newConsole(t, withHook(t, h))
	account := c.open()
	if _, _, page := c.send("/hooks", nil); !strings.Contains(page, "No type code has a hook.") || !strings.Contains(page, "The hook was not asked yet.") {
		t.Fatalf("the hooks page without hooks:\n%s", page)
	}
	policy := func(mode, timeout string) (int, string, string) {
		return c.send("/hooks", url.Values{"key": {c.meta().IdempotencyKey}, "type_code": {" " + coreapp.TypeDeposit + " "}, "mode": {mode}, "timeout_ms": {timeout}})
	}
	if status, _, page := policy("off", "2000"); status != http.StatusUnprocessableEntity || !strings.Contains(page, "timeout_ms") {
		t.Errorf("off with a timeout: status %d:\n%s", status, page)
	}
	if status, _, page := policy("no-such-mode", "2000"); status != http.StatusUnprocessableEntity || !strings.Contains(page, "mode") {
		t.Errorf("a mode the form does not offer: status %d:\n%s", status, page)
	}
	status, at, page := policy("fail_closed", "2000")
	if status != http.StatusOK || at != "/approvals" || !strings.Contains(page, "pre-commit hook for DEPOSIT: fail-closed after 2000 ms") {
		t.Fatalf("the request: status %d at %s:\n%s", status, at, page)
	}
	c.browser(devstack.Checker).approveNext()
	if status, _, page := c.send("/accounts/"+account, posting(c.meta().IdempotencyKey, coreapp.TypeDeposit, "10")); status != http.StatusOK || !strings.Contains(page, "screening_vetoed") {
		t.Errorf("a vetoed deposit: status %d:\n%s", status, page)
	}
	_, _, page = c.send("/hooks", nil)
	for _, want := range []string{
		"<td>DEPOSIT</td><td>fail-closed</td>", `<td class="num">2000</td>`,
		"<td>vetoed</td><td>sanctions_match</td><td>CASE-1</td><td>PostTransaction</td>", `href="/accounts/` + account + `"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the hooks page lacks %q:\n%s", want, page)
		}
	}
}
