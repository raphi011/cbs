// Package app is the back-office console: server-rendered pages over Core's
// command and query API. It has no database and never talks to the Ledger.
// Staff sign in at an OpenID Connect issuer; the console keeps the token in
// a cookie and sends it to Core, which decides who the user is and what
// they may do. Besides the console's cmd, the end-to-end tests import it.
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
	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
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
	Addr    string // listen address; loopback only: the console has no TLS
	CoreURL string // base URL of Core

	// Staff sign in at this OpenID Connect issuer, where the console is the
	// client ClientID. URL is the console's address as the browser sees it,
	// for the redirect back; empty: http:// and the listen address.
	Issuer, ClientID, ClientSecret, URL string
}

// App is the console, listening but not yet serving.
type App struct {
	core     corev1connect.CoreServiceClient
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
	listener net.Listener
	server   *http.Server
}

// New checks the configuration, reads the issuer's discovery document and
// opens the listener. Run serves.
func New(ctx context.Context, cfg Config) (*App, error) {
	if cfg.CoreURL == "" || cfg.Issuer == "" || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("console: Core URL, issuer, client id and client secret must all be configured")
	}
	// The session cookie travels without TLS, so the console must not be
	// reachable from another host.
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("console: listen address: %w", err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("console: listen address %q is not a loopback address", cfg.Addr)
	}
	provider, err := oidc.NewProvider(ctx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("console: identity provider: %w", err)
	}
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, err
	}
	// Every call to Core carries the token of the signed-in user.
	withToken := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", "Bearer "+signedIn(ctx).token)
			return next(ctx, req)
		}
	})
	a := &App{
		core: corev1connect.NewCoreServiceClient(&http.Client{Timeout: 30 * time.Second}, cfg.CoreURL, connect.WithInterceptors(withToken)),
		oauth: oauth2.Config{
			ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, Endpoint: provider.Endpoint(),
			RedirectURL: cmp.Or(cfg.URL, "http://"+listener.Addr().String()) + "/callback", Scopes: []string{oidc.ScopeOpenID, "email"},
		},
		verifier: provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		listener: listener,
	}
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.FileServerFS(static))
	mux.HandleFunc("GET /login", a.login)
	mux.HandleFunc("GET /callback", a.callback)
	mux.HandleFunc("POST /logout", a.logout)
	mux.HandleFunc("GET /{$}", a.session(a.home))
	mux.HandleFunc("GET /accounts", a.session(a.find))
	mux.HandleFunc("POST /accounts", a.session(a.open))
	mux.HandleFunc("GET /accounts/{id}", a.session(func(w http.ResponseWriter, r *http.Request) {
		a.showAccount(w, r, http.StatusOK, postForm{})
	}))
	mux.HandleFunc("POST /accounts/{id}", a.session(a.post))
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

// The session is the issuer's ID token in a cookie. The console checks it
// on every request, to know whom to greet and when to ask for a new
// sign-in; Core checks it again and is the one that decides.
const (
	sessionCookie = "session"
	loginCookie   = "login" // state and nonce of a sign-in under way
)

type user struct{ token, email string }

type userKey struct{}

func signedIn(ctx context.Context) user {
	u, _ := ctx.Value(userKey{}).(user)
	return u
}

// session serves next to a signed-in user and sends everyone else to sign in.
func (a *App) session(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := a.verify(r)
		if !ok {
			toLogin(w, r)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
	}
}

func (a *App) verify(r *http.Request) (user, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return user{}, false
	}
	token, err := a.verifier.Verify(r.Context(), c.Value)
	if err != nil {
		return user{}, false
	}
	u := user{token: c.Value}
	var claims struct {
		Email string `json:"email"`
	}
	if err := token.Claims(&claims); err != nil {
		return user{}, false
	}
	u.email = cmp.Or(claims.Email, token.Subject)
	return u, true
}

// toLogin starts a sign-in. The issuer is another site, which a request
// sent by htmx cannot be redirected to: htmx is told to load the page.
func toLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", "/login")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func (a *App) login(w http.ResponseWriter, r *http.Request) {
	state, nonce := rand.Text(), rand.Text()
	setCookie(w, loginCookie, state+"."+nonce, 600)
	http.Redirect(w, r, a.oauth.AuthCodeURL(state, oidc.Nonce(nonce)), http.StatusFound)
}

// callback is where the issuer sends the browser after a sign-in.
func (a *App) callback(w http.ResponseWriter, r *http.Request) {
	refuse := func(why string, err error) {
		slog.InfoContext(r.Context(), "sign-in refused", "reason", why, "error", err)
		http.Error(w, "The sign-in did not complete. Start again at /login.", http.StatusBadRequest)
	}
	c, err := r.Cookie(loginCookie)
	if err != nil {
		refuse("no sign-in under way", err)
		return
	}
	state, nonce, _ := strings.Cut(c.Value, ".")
	if got := r.URL.Query().Get("state"); got == "" || got != state {
		refuse("state differs", nil)
		return
	}
	token, err := a.oauth.Exchange(r.Context(), r.URL.Query().Get("code"))
	if err != nil {
		refuse("code not exchanged", err)
		return
	}
	raw, _ := token.Extra("id_token").(string)
	idToken, err := a.verifier.Verify(r.Context(), raw)
	if err != nil || idToken.Nonce != nonce {
		refuse("ID token not accepted", err)
		return
	}
	setCookie(w, loginCookie, "", -1)
	setCookie(w, sessionCookie, raw, int(time.Until(idToken.Expiry).Seconds()))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *App) logout(w http.ResponseWriter, r *http.Request) {
	setCookie(w, sessionCookie, "", -1)
	render(w, r, http.StatusOK, signedOut())
}

// newKey is the idempotency key of one rendered form. A form that is sent
// twice sends the same key, and Core executes it once.
func newKey() string { return rand.Text() }

func meta(r *http.Request) *corev1.CommandMeta {
	return &corev1.CommandMeta{IdempotencyKey: r.PostFormValue("key")}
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
	case connect.CodePermissionDenied:
		return http.StatusForbidden, "Not allowed: " + e.Message() + "."
	case connect.CodeUnauthenticated:
		return http.StatusUnauthorized, "Core does not accept this session. Sign out and sign in again."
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
	render(w, r, http.StatusOK, home(signedIn(r.Context()).email, newKey(), ""))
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
		render(w, r, status, home(signedIn(r.Context()).email, formKey(r, status), text))
	case resp.Msg.RejectionReason != "":
		render(w, r, http.StatusOK, home(signedIn(r.Context()).email, newKey(), "Not opened: "+resp.Msg.RejectionReason))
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
		render(w, r, status, home(signedIn(r.Context()).email, newKey(), text))
		return
	}
	form.Key = cmp.Or(form.Key, newKey())
	render(w, r, status, accountPage(signedIn(r.Context()).email, account.Msg.Account, balance.Msg.Balance, list.Msg.Entries, form))
}
