package e2e

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	consoleapp "github.com/raphi011/cbs/console/app"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
)

// console is a browser at a console that runs against the env's Core.
type console struct {
	*env
	url  string
	http *http.Client // keeps the actor cookie, follows redirects
}

func newConsole(t *testing.T) *console {
	t.Helper()
	e := newEnv(t)
	a, err := consoleapp.New(consoleapp.Config{Addr: "127.0.0.1:0", CoreURL: "http://" + e.core.Addr(), Tenant: e.tenant})
	if err != nil {
		t.Fatal(err)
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
	return &console{env: e, url: "http://" + a.Addr(), http: &http.Client{Jar: jar}}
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

	// The selector's actor is the actor of the command.
	if status, _, _ := c.send("/actor", url.Values{"actor": {"root"}}); status != http.StatusBadRequest {
		t.Errorf("actor root: status %d", status)
	}
	if _, _, page := c.send("/actor", url.Values{"actor": {"checker"}}); !strings.Contains(page, `<option value="checker" selected>`) {
		t.Errorf("after choosing checker:\n%s", page)
	}
	_, _, page = c.send(at, posting(c.field(keyField, page), "WITHDRAWAL", "300"))
	withdrawal := c.field(bookedTxn, page)
	for txn, want := range map[string]string{deposit: "maker", withdrawal: "checker"} {
		if got := call(t, c.ledger.GetTransaction, &ledgerv1.GetTransactionRequest{TransactionId: txn}).Actor; got != want {
			t.Errorf("actor of %s: %q, want %q", txn, got, want)
		}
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
}
