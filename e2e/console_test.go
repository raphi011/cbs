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
	"strings"
	"testing"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	consoleapp "github.com/raphi011/cbs/console/app"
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

func newConsole(t *testing.T) *console {
	t.Helper()
	e := newEnv(t)
	// Dex sends the browser back to one address, where `make run` listens.
	// The test's console has that address as its URL and listens elsewhere;
	// the test's browser knows where.
	a, err := consoleapp.New(ctx, consoleapp.Config{
		Addr: "127.0.0.1:0", CoreURL: "http://" + e.core.Addr(), URL: "http://" + devstack.ConsoleAddr,
		Issuer: devstack.Issuer, ClientID: devstack.ClientID, ClientSecret: devstack.ClientSecret,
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
	keyField  = regexp.MustCompile(`name="key" value="([^"]+)"`)
	bookedTxn = regexp.MustCompile(`transaction ([0-9a-f-]{36})`)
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

	// Open: the form sent twice opens one account.
	_, _, home := c.send("/", nil)
	open := url.Values{"key": {c.field(keyField, home)}}
	status, at, page := c.send("/accounts", open)
	account := strings.TrimPrefix(at, "/accounts/")
	if status != http.StatusOK || account == at || !strings.Contains(page, "<dd>active</dd>") || !strings.Contains(page, `id="booked">0<`) {
		t.Fatalf("open: status %d at %s:\n%s", status, at, page)
	}
	if _, again, _ := c.send("/accounts", open); again != at {
		t.Errorf("the open form sent twice: %s, then %s", at, again)
	}
	if _, found, _ := c.send("/accounts?id=+"+account, nil); found != at {
		t.Errorf("find: at %s, want %s", found, at)
	}

	// Deposit: the form sent twice books once, and shows the same outcome.
	key := c.field(keyField, page)
	status, _, page = c.send(at, posting(key, "DEPOSIT", "1000"))
	deposit := c.field(bookedTxn, page)
	if status != http.StatusOK || !strings.Contains(page, `id="booked">1000<`) || c.field(keyField, page) == key {
		t.Errorf("deposit: status %d:\n%s", status, page)
	}
	if _, _, again := c.send(at, posting(key, "DEPOSIT", "1000")); c.field(bookedTxn, again) != deposit {
		t.Errorf("the deposit form sent twice:\n%s", again)
	}
	if entries := c.entries(account); len(entries) != 1 || entries[0].TransactionId != deposit ||
		entries[0].Direction != corev1.Direction_DIRECTION_CREDIT || entries[0].Amount != "1000" || entries[0].BalanceAfter != "1000" {
		t.Fatalf("entries after the deposit sent twice: %v", entries)
	}

	// The signed-in user is the actor of the command.
	_, _, page = c.send(at, posting(c.field(keyField, page), "WITHDRAWAL", "300"))
	withdrawal := c.field(bookedTxn, page)
	_, maker := signIn(t, devstack.Maker)
	if got := call(t, c.ledger.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: withdrawal}).Actor; got != maker {
		t.Errorf("actor of the withdrawal: %q, want the maker's subject %q", got, maker)
	}

	// A rejection is an outcome on the page, and books nothing.
	status, _, page = c.send(at, posting(c.field(keyField, page), "WITHDRAWAL", "701"))
	if status != http.StatusOK || !strings.Contains(page, "Rejected: insufficient_funds") || !strings.Contains(page, `id="available">700<`) {
		t.Errorf("overdraw: status %d:\n%s", status, page)
	}
	// A request Core refuses keeps its key and what was typed.
	key = c.field(keyField, page)
	status, _, page = c.send(at, posting(key, "WITHDRAWAL", "1.5"))
	if status != http.StatusUnprocessableEntity || c.field(keyField, page) != key || !strings.Contains(page, `value="1.5"`) {
		t.Errorf("amount 1.5: status %d:\n%s", status, page)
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
	if w, d := strings.Index(page, withdrawal), strings.Index(page, deposit); w < 0 || d < w || !strings.Contains(page, `id="booked">700<`) {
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
	if status != http.StatusOK || !strings.Contains(page, devstack.Checker) || !strings.Contains(page, `id="booked">700<`) {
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
