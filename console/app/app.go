// Package app is the back-office console: server-rendered pages over Core's
// command and query API. It has no database and never talks to the Ledger.
// Besides the console's cmd, the end-to-end tests import it.
package app

import (
	"cmp"
	"context"
	"crypto/rand"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/a-h/templ"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
)

// htmx 2.0.4, https://unpkg.com/htmx.org@2.0.4/dist/htmx.min.js
//
//go:embed static/htmx.min.js
var static embed.FS

// What the console can open and post: the product and the posting rules of
// Core's bootstrap template.
const productCurrentAccount = "current_account"

var typeCodes = []string{"DEPOSIT", "WITHDRAWAL"}

type Config struct {
	Addr    string // listen address; loopback only until staff sign in
	CoreURL string // base URL of Core
	// Tenant goes into the Cbs-Tenant header of every call. A placeholder:
	// from chunk 4 the tenant comes from the signed-in user's credential.
	Tenant id.ID
}

// App is the console, listening but not yet serving.
type App struct {
	core     corev1connect.CoreServiceClient
	listener net.Listener
	server   *http.Server
}

// New checks the configuration and opens the listener. Run serves.
func New(cfg Config) (*App, error) {
	if cfg.CoreURL == "" || cfg.Tenant.IsZero() {
		return nil, errors.New("console: Core URL and tenant must both be configured")
	}
	// Anyone who reaches the console acts as maker or checker of the tenant
	// (chunk 4 adds sign-in), so it must not be reachable from another host.
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("console: listen address: %w", err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("console: listen address %q is not a loopback address", cfg.Addr)
	}
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, err
	}
	withTenant := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set(tenant.Header, cfg.Tenant.String())
			return next(ctx, req)
		}
	})
	a := &App{
		core:     corev1connect.NewCoreServiceClient(&http.Client{Timeout: 30 * time.Second}, cfg.CoreURL, connect.WithInterceptors(withTenant)),
		listener: listener,
	}
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.FileServerFS(static))
	mux.HandleFunc("GET /{$}", a.home)
	mux.HandleFunc("POST /actor", a.setActor)
	mux.HandleFunc("GET /accounts", a.find)
	mux.HandleFunc("POST /accounts", a.open)
	mux.HandleFunc("GET /accounts/{id}", func(w http.ResponseWriter, r *http.Request) {
		a.showAccount(w, r, http.StatusOK, postForm{})
	})
	mux.HandleFunc("POST /accounts/{id}", a.post)
	// A page of another site must not post a form here.
	a.server = &http.Server{Handler: http.NewCrossOriginProtection().Handler(mux), ReadHeaderTimeout: 10 * time.Second}
	return a, nil
}

// Addr is the address the App listens on.
func (a *App) Addr() string { return a.listener.Addr().String() }

// Run serves the pages until ctx is done.
func (a *App) Run(ctx context.Context) error {
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		grace, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		if err := a.server.Shutdown(grace); err != nil {
			_ = a.server.Close()
		}
	}()
	err := a.server.Serve(a.listener)
	if errors.Is(err, http.ErrServerClosed) {
		<-stopped
		return nil
	}
	return err
}

// The actor is whoever the selector in the page header says, kept in a
// cookie. A placeholder: chunk 4 replaces it with the signed-in user.
const actorCookie = "actor"

func actor(r *http.Request) string {
	if c, err := r.Cookie(actorCookie); err == nil && c.Value == "checker" {
		return "checker"
	}
	return "maker"
}

func (a *App) setActor(w http.ResponseWriter, r *http.Request) {
	value := r.PostFormValue("actor")
	if value != "maker" && value != "checker" {
		http.Error(w, "actor is maker or checker", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: actorCookie, Value: value, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	if r.Header.Get("HX-Request") != "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// newKey is the idempotency key of one rendered form. A form that is sent
// twice sends the same key, and Core executes it once.
func newKey() string { return rand.Text() }

func meta(r *http.Request) *corev1.CommandMeta {
	return &corev1.CommandMeta{IdempotencyKey: r.PostFormValue("key"), Actor: actor(r)}
}

func render(w http.ResponseWriter, r *http.Request, status int, page templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// A form from the browser's cache would carry a key that was used.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := page.Render(r.Context(), w); err != nil {
		slog.ErrorContext(r.Context(), "render", "path", r.URL.Path, "error", err)
	}
}

// problem is the status and the text the page shows for a failed call.
func problem(ctx context.Context, err error) (int, string) {
	var e *connect.Error
	errors.As(err, &e)
	switch connect.CodeOf(err) {
	case connect.CodeNotFound:
		return http.StatusNotFound, e.Message()
	case connect.CodeInvalidArgument:
		return http.StatusUnprocessableEntity, e.Message()
	case connect.CodeAlreadyExists:
		return http.StatusConflict, "This form was sent before with other values. Check the postings before trying again."
	}
	slog.ErrorContext(ctx, "core call", "error", err)
	return http.StatusBadGateway, "Core did not answer. A form can be sent again: it is executed once."
}

// formKey is the key the next render of a form carries: the one it had, so
// that a retry is the same command, unless Core has refused that key.
func formKey(r *http.Request, status int) string {
	if key := r.PostFormValue("key"); key != "" && status != http.StatusConflict {
		return key
	}
	return newKey()
}

func (a *App) home(w http.ResponseWriter, r *http.Request) {
	render(w, r, http.StatusOK, home(actor(r), newKey(), ""))
}

func (a *App) find(w http.ResponseWriter, r *http.Request) {
	accountID := strings.TrimSpace(r.URL.Query().Get("id"))
	if accountID == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/accounts/"+url.PathEscape(accountID), http.StatusSeeOther)
}

func (a *App) open(w http.ResponseWriter, r *http.Request) {
	resp, err := a.core.OpenAccount(r.Context(), connect.NewRequest(&corev1.OpenAccountRequest{Meta: meta(r), ProductCode: productCurrentAccount}))
	switch {
	case err != nil:
		status, text := problem(r.Context(), err)
		render(w, r, status, home(actor(r), formKey(r, status), text))
	case resp.Msg.RejectionReason != "":
		render(w, r, http.StatusOK, home(actor(r), newKey(), "Not opened: "+resp.Msg.RejectionReason))
	default:
		http.Redirect(w, r, "/accounts/"+resp.Msg.AccountId, http.StatusSeeOther)
	}
}

// postForm is the state of the posting form on the account page.
type postForm struct {
	Key, TypeCode, Amount string
	Outcome               string // what the command that was just sent did
	Failed                bool   // the outcome is a rejection or a problem
}

func (a *App) post(w http.ResponseWriter, r *http.Request) {
	form := postForm{TypeCode: r.PostFormValue("type_code"), Amount: strings.TrimSpace(r.PostFormValue("amount"))}
	resp, err := a.core.PostTransaction(r.Context(), connect.NewRequest(&corev1.PostTransactionRequest{
		Meta: meta(r), TypeCode: form.TypeCode, AccountId: r.PathValue("id"), Amount: form.Amount,
	}))
	status := http.StatusOK
	switch {
	case err != nil:
		form.Failed = true
		status, form.Outcome = problem(r.Context(), err)
		form.Key = formKey(r, status)
	case resp.Msg.RejectionReason != "":
		// A rejection is the command's outcome, not a failure of the page.
		form = postForm{Outcome: "Rejected: " + resp.Msg.RejectionReason, Failed: true}
	default:
		form = postForm{Outcome: "Booked: " + strings.ToLower(form.TypeCode) + " of " + form.Amount + ", transaction " + resp.Msg.TransactionId}
	}
	a.showAccount(w, r, status, form)
}

func (a *App) showAccount(w http.ResponseWriter, r *http.Request, status int, form postForm) {
	ctx, accountID := r.Context(), r.PathValue("id")
	account, err := a.core.GetAccount(ctx, connect.NewRequest(&corev1.GetAccountRequest{AccountId: accountID}))
	var balance *connect.Response[corev1.GetBalanceResponse]
	if err == nil {
		balance, err = a.core.GetBalance(ctx, connect.NewRequest(&corev1.GetBalanceRequest{AccountId: accountID}))
	}
	var list *connect.Response[corev1.ListTransactionsResponse]
	if err == nil {
		list, err = a.core.ListTransactions(ctx, connect.NewRequest(&corev1.ListTransactionsRequest{AccountId: accountID}))
	}
	if err != nil {
		status, text := problem(ctx, err)
		render(w, r, status, home(actor(r), newKey(), text))
		return
	}
	form.Key = cmp.Or(form.Key, newKey())
	render(w, r, status, accountPage(actor(r), account.Msg.Account, balance.Msg.Balance, list.Msg.Entries, form))
}
