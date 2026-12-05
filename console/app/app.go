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
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/a-h/templ"
	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/money"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// htmx 2.0.4, https://unpkg.com/htmx.org@2.0.4/dist/htmx.min.js
//
//go:embed static/htmx.min.js
var static embed.FS

// What the console can open and post: the product and the posting rules of
// Core's bootstrap template.
// The products a tenant starts with: for natural and for legal persons.
const (
	productCurrentAccount  = "current_account"
	productBusinessAccount = "business_account"
)

var typeCodes = []string{"DEPOSIT", "WITHDRAWAL"}

type Config struct {
	Addr    string // listen address; loopback only: the console has no TLS
	CoreURL string // base URL of Core

	// Staff sign in at this OpenID Connect issuer, where the console is the
	// client ClientID. URL is the console's address as the browser sees it,
	// for the redirect back; empty: http:// and the listen address.
	Issuer, ClientID, ClientSecret, URL string

	Clock clock.Clock // nil: the system's
}

// App is the console, listening but not yet serving.
type App struct {
	core     corev1connect.CoreServiceClient
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
	listener net.Listener
	clock    clock.Clock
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
		clock:    cmp.Or[clock.Clock](cfg.Clock, clock.System{}),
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
	mux.HandleFunc("POST /accounts/{id}/{action}", a.session(a.act))
	mux.HandleFunc("POST /parties", a.session(a.partyStatus))
	mux.HandleFunc("GET /suspense", a.session(func(w http.ResponseWriter, r *http.Request) {
		a.showSuspense(w, r, http.StatusOK, "", false)
	}))
	mux.HandleFunc("POST /suspense/{id}", a.session(a.clearSuspense))
	mux.HandleFunc("GET /hooks", a.session(func(w http.ResponseWriter, r *http.Request) {
		a.showHooks(w, r, http.StatusOK, "", false)
	}))
	mux.HandleFunc("POST /hooks", a.session(a.setHookPolicy))
	mux.HandleFunc("GET /entities", a.session(func(w http.ResponseWriter, r *http.Request) {
		a.showEntities(w, r, http.StatusOK, "", false)
	}))
	mux.HandleFunc("POST /entities", a.session(a.createEntity))
	mux.HandleFunc("POST /entities/products", a.session(a.copyProduct))
	mux.HandleFunc("GET /approvals", a.session(func(w http.ResponseWriter, r *http.Request) {
		a.showApprovals(w, r, http.StatusOK, decision{})
	}))
	mux.HandleFunc("POST /approvals/{id}", a.session(a.decide))
	mux.HandleFunc("GET /operations", a.session(func(w http.ResponseWriter, r *http.Request) {
		a.showOperations(w, r, http.StatusOK, repair{})
	}))
	mux.HandleFunc("POST /operations/{queue}/{id}", a.session(a.repair))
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

// meta is issued when the form is sent: the key is the form's, so sending
// it again is a replay whatever the time.
func (a *App) meta(r *http.Request) *corev1.CommandMeta {
	return &corev1.CommandMeta{IdempotencyKey: r.PostFormValue("key"), IssuedAt: timestamppb.New(a.clock.Now())}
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
	case connect.CodeAborted:
		// Nothing was recorded: sending it again is a new command.
		return http.StatusConflict, "Not done: " + e.Message() + "."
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
	a.showHome(w, r, http.StatusOK, newKey(), "", false)
}

// showHome renders the start page, which is also where a page that could
// not be shown ends up: key is the opening form's, outcome what to say.
func (a *App) showHome(w http.ResponseWriter, r *http.Request, status int, key, outcome string, failed bool) {
	var accounts []*corev1.Account
	entity := r.URL.Query().Get("entity") // the filter of the list
	list, err := a.core.ListAccounts(r.Context(), connect.NewRequest(&corev1.ListAccountsRequest{EntityCode: entity}))
	switch {
	case err == nil:
		accounts = list.Msg.Accounts
	case outcome == "":
		_, outcome = problem(r.Context(), err)
		failed = true
	}
	var entities []*corev1.Entity
	listed, err := a.core.ListEntities(r.Context(), connect.NewRequest(&corev1.ListEntitiesRequest{}))
	switch {
	case err == nil:
		entities = listed.Msg.Entities
	case outcome == "":
		_, outcome = problem(r.Context(), err)
		failed = true
	}
	render(w, r, status, home(signedIn(r.Context()).email, key, outcome, failed, accounts, entities, entity))
}

func (a *App) showEntities(w http.ResponseWriter, r *http.Request, status int, outcome string, failed bool) {
	list, err := a.core.ListEntities(r.Context(), connect.NewRequest(&corev1.ListEntitiesRequest{}))
	if err != nil {
		status, text := problem(r.Context(), err)
		a.showHome(w, r, status, newKey(), text, true)
		return
	}
	render(w, r, status, entitiesPage(signedIn(r.Context()).email, outcome, failed, list.Msg.Entities))
}

func (a *App) showSuspense(w http.ResponseWriter, r *http.Request, status int, outcome string, failed bool) {
	list, err := a.core.ListSuspenseItems(r.Context(), connect.NewRequest(&corev1.ListSuspenseItemsRequest{}))
	var units map[string]unit
	if err == nil {
		units, err = a.units(r.Context())
	}
	if err != nil {
		status, text := problem(r.Context(), err)
		a.showHome(w, r, status, newKey(), text, true)
		return
	}
	render(w, r, status, suspensePage(signedIn(r.Context()).email, outcome, failed, list.Msg.Items, units))
}

// clearSuspense asks to apply an item to an account or to send it back; a
// checker approves it.
func (a *App) clearSuspense(w http.ResponseWriter, r *http.Request) {
	req := &corev1.ClearSuspenseItemRequest{Meta: a.meta(r), ItemId: r.PathValue("id")}
	req.Resolution = &corev1.ClearSuspenseItemRequest_ReturnToSender{ReturnToSender: true}
	switch r.PostFormValue("resolution") {
	case "apply":
		req.Resolution = &corev1.ClearSuspenseItemRequest_ApplyToAccountId{ApplyToAccountId: strings.TrimSpace(r.PostFormValue("account_id"))}
	case "freeze":
		req.Resolution = &corev1.ClearSuspenseItemRequest_FreezeOnAccountId{FreezeOnAccountId: strings.TrimSpace(r.PostFormValue("account_id"))}
	}
	rejection, _, err := send(r.Context(), a.core.ClearSuspenseItem, req)
	switch {
	case err != nil:
		status, text := problem(r.Context(), err)
		a.showSuspense(w, r, status, text, true)
	case rejection != "":
		a.showSuspense(w, r, http.StatusOK, "Not asked for: "+rejection, true)
	default:
		http.Redirect(w, r, "/approvals", http.StatusSeeOther)
	}
}

func (a *App) showHooks(w http.ResponseWriter, r *http.Request, status int, outcome string, failed bool) {
	policies, err := a.core.ListHookPolicies(r.Context(), connect.NewRequest(&corev1.ListHookPoliciesRequest{}))
	if err != nil {
		status, text := problem(r.Context(), err)
		a.showHome(w, r, status, newKey(), text, true)
		return
	}
	decisions, err := a.core.ListHookDecisions(r.Context(), connect.NewRequest(&corev1.ListHookDecisionsRequest{}))
	if err != nil {
		status, text := problem(r.Context(), err)
		a.showHome(w, r, status, newKey(), text, true)
		return
	}
	render(w, r, status, hooksPage(signedIn(r.Context()).email, outcome, failed, policies.Msg.Policies, decisions.Msg.Decisions))
}

// vetoAction is divert if the form names the type code to divert with.
func vetoAction(divertTypeCode string) corev1.VetoAction {
	if divertTypeCode != "" {
		return corev1.VetoAction_VETO_ACTION_DIVERT
	}
	return corev1.VetoAction_VETO_ACTION_REJECT
}

// The modes the policy form offers, by the name it sends.
var hookModes = map[string]corev1.HookMode{
	"fail_closed": corev1.HookMode_HOOK_MODE_FAIL_CLOSED,
	"fail_open":   corev1.HookMode_HOOK_MODE_FAIL_OPEN,
	"off":         corev1.HookMode_HOOK_MODE_OFF,
}

// setHookPolicy asks for a type code's policy; it applies once a checker
// approves.
func (a *App) setHookPolicy(w http.ResponseWriter, r *http.Request) {
	divert := strings.TrimSpace(r.PostFormValue("divert_type_code"))
	timeout, _ := strconv.Atoi(r.PostFormValue("timeout_ms")) // not a number: 0, which Core refuses unless the mode is off
	rejection, _, err := send(r.Context(), a.core.SetHookPolicy, &corev1.SetHookPolicyRequest{
		Meta: a.meta(r), TypeCode: strings.TrimSpace(r.PostFormValue("type_code")), Mode: hookModes[r.PostFormValue("mode")], TimeoutMs: int32(timeout),
		VetoAction: vetoAction(divert), DivertTypeCode: divert,
	})
	switch {
	case err != nil:
		status, text := problem(r.Context(), err)
		a.showHooks(w, r, status, text, true)
	case rejection != "":
		a.showHooks(w, r, http.StatusOK, "Not asked for: "+rejection, true)
	default:
		http.Redirect(w, r, "/approvals", http.StatusSeeOther)
	}
}

func hookMode(m corev1.HookMode) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(m.String(), "HOOK_MODE_")), "_", "-")
}

func suspenseReason(r corev1.SuspenseReason) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(r.String(), "SUSPENSE_REASON_")), "_", " ")
}

// createEntity asks for an entity; it exists once a checker approves.
func (a *App) createEntity(w http.ResponseWriter, r *http.Request) {
	digits, _ := strconv.Atoi(r.PostFormValue("account_digits")) // not a number: 0, which Core refuses
	field := func(name string) string { return strings.TrimSpace(r.PostFormValue(name)) }
	rejection, _, err := send(r.Context(), a.core.CreateEntity, &corev1.CreateEntityRequest{
		Meta: a.meta(r), Code: field("code"), Name: field("name"), Country: field("country"),
		FunctionalCurrency: field("functional_currency"), BankCode: field("bank_code"), AccountDigits: int32(digits),
	})
	switch {
	case err != nil:
		status, text := problem(r.Context(), err)
		a.showEntities(w, r, status, text, true)
	case rejection != "":
		a.showEntities(w, r, http.StatusOK, "Not created: "+rejection, true)
	default:
		http.Redirect(w, r, "/approvals", http.StatusSeeOther)
	}
}

func (a *App) copyProduct(w http.ResponseWriter, r *http.Request) {
	rejection, _, err := send(r.Context(), a.core.CopyProduct, &corev1.CopyProductRequest{
		Meta: a.meta(r), ProductCode: strings.TrimSpace(r.PostFormValue("product_code")),
		FromEntityCode: r.PostFormValue("from_entity_code"), ToEntityCode: r.PostFormValue("to_entity_code"),
	})
	switch {
	case err != nil:
		status, text := problem(r.Context(), err)
		a.showEntities(w, r, status, text, true)
	case rejection != "":
		a.showEntities(w, r, http.StatusOK, "Not copied: "+rejection, true)
	default:
		a.showEntities(w, r, http.StatusOK, "Product copied.", false)
	}
}

func (a *App) find(w http.ResponseWriter, r *http.Request) {
	accountID := strings.TrimSpace(r.URL.Query().Get("id"))
	if accountID == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/accounts/"+url.PathEscape(accountID), http.StatusSeeOther)
}

// send calls a command of Core and returns what every command's answer
// has: the rejection, and for one that needs a checker the approval.
func send[Req, Resp any](ctx context.Context, command func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error), req *Req) (rejection, approvalID string, err error) {
	resp, err := command(ctx, connect.NewRequest(req))
	if err != nil {
		return "", "", err
	}
	if m, ok := any(resp.Msg).(interface{ GetRejectionReason() string }); ok {
		rejection = m.GetRejectionReason()
	}
	if m, ok := any(resp.Msg).(interface{ GetApprovalId() string }); ok {
		approvalID = m.GetApprovalId()
	}
	return rejection, approvalID, nil
}

// open asks for an account; it exists once a checker approves.
func (a *App) open(w http.ResponseWriter, r *http.Request) {
	// The asset is the product's, which the console does not know before
	// the account is open: a rule typed here has no amounts (G211).
	signers, err := readSigners(r.PostFormValue("signers"))
	var rule []*corev1.SigningClause
	if err == nil {
		rule, err = unit{}.readRule(r.PostFormValue("signing_rule"))
	}
	var rejection string
	if err == nil {
		rejection, _, err = send(r.Context(), a.core.OpenAccount, &corev1.OpenAccountRequest{
			Meta: a.meta(r), ProductCode: r.PostFormValue("product_code"), PartyId: strings.TrimSpace(r.PostFormValue("party_id")),
			EntityCode: r.PostFormValue("entity_code"), Signers: signers, SigningRule: rule,
		})
	}
	switch {
	case err != nil:
		status, text := problem(r.Context(), err)
		a.showHome(w, r, status, formKey(r, status), text, true)
	case rejection != "":
		a.showHome(w, r, http.StatusOK, newKey(), "Not opened: "+rejection, true)
	default:
		http.Redirect(w, r, "/approvals", http.StatusSeeOther)
	}
}

func (a *App) partyStatus(w http.ResponseWriter, r *http.Request) {
	partyID := strings.TrimSpace(r.PostFormValue("party_id"))
	status := corev1.PartyStatus_PARTY_STATUS_UNVERIFIED
	if r.PostFormValue("status") == "verified" {
		status = corev1.PartyStatus_PARTY_STATUS_VERIFIED
	}
	kind := corev1.PartyKind_PARTY_KIND_NATURAL
	if r.PostFormValue("kind") == "legal" {
		kind = corev1.PartyKind_PARTY_KIND_LEGAL
	}
	resp, err := a.core.SetPartyStatus(r.Context(), connect.NewRequest(&corev1.SetPartyStatusRequest{Meta: a.meta(r), PartyId: partyID, Status: status, Kind: kind}))
	if err != nil {
		status, text := problem(r.Context(), err)
		a.showHome(w, r, status, newKey(), text, true)
		return
	}
	if rejection := resp.Msg.RejectionReason; rejection != "" {
		a.showHome(w, r, http.StatusOK, newKey(), "Not set: "+rejection, true)
		return
	}
	text := "Party " + partyID + ", a " + partyKind(kind) + " person, is " + r.PostFormValue("status") + "."
	if n := len(resp.Msg.ActivatedAccountIds); n > 0 {
		text += " Activated: " + strings.Join(resp.Msg.ActivatedAccountIds, ", ") + "."
	}
	a.showHome(w, r, http.StatusOK, newKey(), text, false)
}

// unit is how amounts of one asset are shown and read (C57): Core's
// contract has integers in the smallest unit, staff see and type decimals.
// The zero unit is an asset Core did not list; its amounts stay integers and
// say so.
type unit struct {
	Code  string
	Scale int
}

// show is the decimal form of an amount Core sent.
func (u unit) show(units string) string {
	a, err := money.Parse(units)
	if err != nil {
		return units
	}
	if u.Code == "" {
		return units + " smallest units"
	}
	return a.Format(u.Scale)
}

func (u unit) withCode(units string) string {
	if u.Code == "" {
		return u.show(units)
	}
	return u.show(units) + " " + u.Code
}

// read is the amount for Core of a decimal that staff typed. More decimal
// places than the asset has are refused, not rounded.
func (u unit) read(field, typed string) (string, error) {
	a, err := money.ParseDecimal(typed, u.Scale)
	if err != nil || u.Code == "" {
		return "", connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("%s: must be a number with at most %d decimal places", field, u.Scale))
	}
	return a.String(), nil
}

// units returns the tenant's assets by asset id.
func (a *App) units(ctx context.Context) (map[string]unit, error) {
	list, err := a.core.ListAssets(ctx, connect.NewRequest(&corev1.ListAssetsRequest{}))
	if err != nil {
		return nil, err
	}
	units := map[string]unit{}
	for _, asset := range list.Msg.Assets {
		units[asset.AssetId] = unit{Code: asset.Code, Scale: int(asset.Scale)}
	}
	return units, nil
}

// unitOf returns the unit of the account's asset.
func (a *App) unitOf(ctx context.Context, accountID string) (unit, error) {
	account, err := a.core.GetAccount(ctx, connect.NewRequest(&corev1.GetAccountRequest{AccountId: accountID}))
	if err != nil {
		return unit{}, err
	}
	units, err := a.units(ctx)
	return units[account.Msg.Account.AssetId], err
}

// postForm is the state of the forms on the account page.
type postForm struct {
	Key, Action      string // the key of the form that was sent, if it can be sent again
	TypeCode, Amount string
	Outcome          string // what the command that was just sent did
	Failed           bool   // the outcome is a rejection or a problem
}

// key is the idempotency key of the form of an action: the one it was sent
// with if Core has not decided on it, else a new one.
func (f postForm) key(action string) string {
	if f.Action == action && f.Key != "" {
		return f.Key
	}
	return newKey()
}

func (a *App) post(w http.ResponseWriter, r *http.Request) {
	form := postForm{Action: "post", TypeCode: r.PostFormValue("type_code"), Amount: strings.TrimSpace(r.PostFormValue("amount"))}
	u, err := a.unitOf(r.Context(), r.PathValue("id"))
	var amount string
	if err == nil {
		amount, err = u.read("amount", form.Amount)
	}
	var resp *connect.Response[corev1.PostTransactionResponse]
	if err == nil {
		resp, err = a.core.PostTransaction(r.Context(), connect.NewRequest(&corev1.PostTransactionRequest{
			Meta: a.meta(r), TypeCode: form.TypeCode, AccountId: r.PathValue("id"), Amount: amount,
		}))
	}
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
		form = postForm{Outcome: "Booked: " + strings.ToLower(form.TypeCode) + " of " + u.withCode(amount) + ", transaction " + resp.Msg.TransactionId}
	}
	a.showAccount(w, r, status, form)
}

// act sends one of the lifecycle commands of the account page.
func (a *App) act(w http.ResponseWriter, r *http.Request) {
	ctx, accountID, action := r.Context(), r.PathValue("id"), r.PathValue("action")
	value := func(name string) string { return strings.TrimSpace(r.PostFormValue(name)) }
	debits, credits := value("debits") != "", value("credits") != ""
	var rejection, approvalID string
	var err error
	switch action {
	case "block":
		rejection, _, err = send(ctx, a.core.BlockAccount, &corev1.BlockAccountRequest{Meta: a.meta(r), AccountId: accountID, Debits: debits, Credits: credits})
	case "unblock":
		rejection, approvalID, err = send(ctx, a.core.UnblockAccount, &corev1.UnblockAccountRequest{Meta: a.meta(r), AccountId: accountID, Debits: debits, Credits: credits})
	case "freeze":
		rejection, approvalID, err = send(ctx, a.core.FreezeAccount, &corev1.FreezeAccountRequest{Meta: a.meta(r), AccountId: accountID, AuthorityRef: value("authority_ref")})
	case "unfreeze":
		rejection, approvalID, err = send(ctx, a.core.UnfreezeAccount, &corev1.UnfreezeAccountRequest{Meta: a.meta(r), AccountId: accountID})
	case "limit", "adjust":
		var u unit
		var amount string
		if u, err = a.unitOf(ctx, accountID); err != nil {
			break
		}
		if action == "limit" {
			if amount, err = u.read("limit", value("limit")); err == nil {
				rejection, approvalID, err = send(ctx, a.core.SetOverdraftLimit, &corev1.SetOverdraftLimitRequest{Meta: a.meta(r), AccountId: accountID, Limit: amount})
			}
		} else if amount, err = u.read("amount", value("amount")); err == nil {
			rejection, approvalID, err = send(ctx, a.core.PostManualAdjustment, &corev1.PostManualAdjustmentRequest{
				Meta: a.meta(r), AccountId: accountID, Direction: corev1.Direction(corev1.Direction_value[value("direction")]),
				Amount: amount, ReasonCode: value("reason_code"), DocumentRef: value("document_ref"),
			})
		}
	case "party":
		rejection, approvalID, err = send(ctx, a.core.SetPartyRole, &corev1.SetPartyRoleRequest{
			Meta: a.meta(r), AccountId: accountID, PartyId: value("party_id"),
			Role: corev1.PartyRole(corev1.PartyRole_value[value("role")]), Remove: value("role") == "remove",
			SigningClass: signingClasses[value("signing_class")],
		})
	case "rule":
		var u unit
		var clauses []*corev1.SigningClause
		if u, err = a.unitOf(ctx, accountID); err != nil {
			break
		}
		if clauses, err = u.readRule(value("rule")); err == nil {
			rejection, approvalID, err = send(ctx, a.core.SetSigningRule, &corev1.SetSigningRuleRequest{Meta: a.meta(r), AccountId: accountID, Clauses: clauses})
		}
	case "close":
		rejection, approvalID, err = send(ctx, a.core.CloseAccount, &corev1.CloseAccountRequest{Meta: a.meta(r), AccountId: accountID})
	case "complete":
		rejection, _, err = send(ctx, a.core.CompleteClosure, &corev1.CompleteClosureRequest{Meta: a.meta(r), AccountId: accountID})
	case "fee":
		rejection, _, err = send(ctx, a.core.ChargeFee, &corev1.ChargeFeeRequest{Meta: a.meta(r), AccountId: accountID})
	default:
		http.NotFound(w, r)
		return
	}
	form, status := postForm{}, http.StatusOK
	switch {
	case err != nil:
		form.Failed, form.Action = true, action
		status, form.Outcome = problem(ctx, err)
		form.Key = formKey(r, status)
	case rejection != "":
		form = postForm{Outcome: "Rejected: " + rejection, Failed: true}
	case approvalID != "":
		form.Outcome = "Requested: " + action + " waits for a checker, approval " + approvalID
	default:
		form.Outcome = "Done: " + action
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
	var units map[string]unit
	if err == nil {
		units, err = a.units(ctx)
	}
	if err != nil {
		status, text := problem(ctx, err)
		a.showHome(w, r, status, newKey(), text, true)
		return
	}
	render(w, r, status, accountPage(signedIn(r.Context()).email, account.Msg.Account, units[account.Msg.Account.AssetId], balance.Msg.Balance, list.Msg.Entries, form))
}

// decision is what the approvals page says about the decision just sent.
type decision struct {
	Outcome   string
	Failed    bool
	AccountID string // of the approved command, to go and look
	// The form that can be sent again with its key: Core has not decided.
	ApprovalID, Decision, Key string
}

func (d decision) key(approvalID, name string) string {
	if d.ApprovalID == approvalID && d.Decision == name && d.Key != "" {
		return d.Key
	}
	return newKey()
}

func (a *App) decide(w http.ResponseWriter, r *http.Request) {
	ctx, approvalID := r.Context(), r.PathValue("id")
	d, status := decision{Outcome: "Approved."}, http.StatusOK
	var rejection string
	var err error
	if r.PostFormValue("decision") == "reject" {
		d.Outcome = "Rejected the request."
		rejection, _, err = send(ctx, a.core.Reject, &corev1.RejectRequest{Meta: a.meta(r), ApprovalId: approvalID})
	} else {
		var resp *connect.Response[corev1.ApproveResponse]
		if resp, err = a.core.Approve(ctx, connect.NewRequest(&corev1.ApproveRequest{Meta: a.meta(r), ApprovalId: approvalID})); err == nil {
			rejection, d.AccountID = resp.Msg.RejectionReason, resp.Msg.AccountId
		}
	}
	switch {
	case err != nil:
		d = decision{Failed: true, ApprovalID: approvalID, Decision: r.PostFormValue("decision")}
		status, d.Outcome = problem(ctx, err)
		d.Key = formKey(r, status)
	case rejection != "":
		d.Outcome, d.Failed = "Not done: "+rejection, true
	}
	a.showApprovals(w, r, status, d)
}

func (a *App) showApprovals(w http.ResponseWriter, r *http.Request, status int, d decision) {
	entity := r.URL.Query().Get("entity") // the filter of the list
	list, err := a.core.ListApprovals(r.Context(), connect.NewRequest(&corev1.ListApprovalsRequest{EntityCode: entity}))
	var entities *connect.Response[corev1.ListEntitiesResponse]
	if err == nil {
		entities, err = a.core.ListEntities(r.Context(), connect.NewRequest(&corev1.ListEntitiesRequest{}))
	}
	// The unit of each request that names an amount, by approval id.
	units := map[string]unit{}
	for i := 0; err == nil && i < len(list.Msg.Approvals); i++ {
		switch p := list.Msg.Approvals[i]; p.GetCommand().GetCommand().(type) {
		case *corev1.PendingCommand_SetOverdraftLimit, *corev1.PendingCommand_PostManualAdjustment, *corev1.PendingCommand_SetSigningRule:
			units[p.ApprovalId], err = a.unitOf(r.Context(), p.AccountId)
		}
	}
	if err != nil {
		status, text := problem(r.Context(), err)
		a.showHome(w, r, status, newKey(), text, true)
		return
	}
	render(w, r, status, approvalsPage(signedIn(r.Context()).email, list.Msg.Approvals, units, d, entities.Msg.Entities, entity))
}

// repair is what the operations page says about the form just sent.
type repair struct {
	Outcome string
	Failed  bool
	// The form that can be sent again with its key: Core has not decided.
	Queue, ID, Key string
}

func (p repair) key(queue, target string) string {
	if p.Queue == queue && p.ID == target && p.Key != "" {
		return p.Key
	}
	return newKey()
}

// repair sends a form of the operations page: a stuck intent to resolve, a
// failed job to run again, or a day of a calendar.
func (a *App) repair(w http.ResponseWriter, r *http.Request) {
	ctx, queue, target := r.Context(), r.PathValue("queue"), r.PathValue("id")
	var out repair
	var rejection string
	var err error
	switch queue {
	case "intents":
		var resp *connect.Response[corev1.ResolveIntentResponse]
		if resp, err = a.core.ResolveIntent(ctx, connect.NewRequest(&corev1.ResolveIntentRequest{Meta: a.meta(r), IntentId: target})); err == nil {
			rejection = resp.Msg.RejectionReason
			out.Outcome = "Failed: the Ledger never executed the command. It can be entered again."
			if resp.Msg.Resolution == "confirmed" {
				out.Outcome = "Confirmed: the Ledger had executed the command, and its outcome is recorded now."
			}
		}
	case "jobs":
		jobID, _ := strconv.ParseInt(target, 10, 64)
		rejection, _, err = send(ctx, a.core.RetryJob, &corev1.RetryJobRequest{Meta: a.meta(r), JobId: jobID})
		out.Outcome = "The job runs again."
	case "calendars":
		day, business := strings.TrimSpace(r.PostFormValue("day")), r.PostFormValue("business") == "yes"
		rejection, _, err = send(ctx, a.core.SetCalendarDay, &corev1.SetCalendarDayRequest{Meta: a.meta(r), CalendarId: target, Day: day, Business: business})
		out.Outcome = "Done: " + day + " is " + map[bool]string{true: "a business day.", false: "not a business day."}[business]
	default:
		http.NotFound(w, r)
		return
	}
	status := http.StatusOK
	switch {
	case err != nil:
		out = repair{Failed: true, Queue: queue, ID: target}
		status, out.Outcome = problem(ctx, err)
		out.Key = formKey(r, status)
	case rejection != "":
		out = repair{Outcome: "Not done: " + rejection, Failed: true}
	}
	a.showOperations(w, r, status, out)
}

func (a *App) showOperations(w http.ResponseWriter, r *http.Request, status int, p repair) {
	ctx := r.Context()
	calendars, err := a.core.ListCalendars(ctx, connect.NewRequest(&corev1.ListCalendarsRequest{}))
	var stuck *connect.Response[corev1.ListStuckIntentsResponse]
	if err == nil {
		stuck, err = a.core.ListStuckIntents(ctx, connect.NewRequest(&corev1.ListStuckIntentsRequest{}))
	}
	var failed *connect.Response[corev1.ListFailedJobsResponse]
	if err == nil {
		failed, err = a.core.ListFailedJobs(ctx, connect.NewRequest(&corev1.ListFailedJobsRequest{}))
		// The queue of the whole tenant: someone of one entity sees the rest
		// of the page without it.
		if connect.CodeOf(err) == connect.CodePermissionDenied {
			failed, err = connect.NewResponse(&corev1.ListFailedJobsResponse{}), nil
		}
	}
	if err != nil {
		status, text := problem(ctx, err)
		a.showHome(w, r, status, newKey(), text, true)
		return
	}
	render(w, r, status, operationsPage(signedIn(ctx).email, calendars.Msg.Calendars, stuck.Msg.Intents, failed.Msg.Jobs, p))
}

// iban is the account's first IBAN that is not retired.
func iban(a *corev1.Account) string {
	for _, i := range a.Identifiers {
		if i.Type == "iban" && i.Status != "retired" {
			return i.Value
		}
	}
	return ""
}

// partyIDs are the parties of the accounts, each once: what the forms that
// ask for a party suggest.
func partyIDs(accounts []*corev1.Account) []string {
	var ids []string
	for _, a := range accounts {
		for _, p := range a.Parties {
			ids = append(ids, p.PartyId)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// details says in a line what a pending command asks for; u is the unit of
// its amount, if it has one.
func details(c *corev1.PendingCommand, u unit) string {
	which := func(debits, credits bool) string {
		switch {
		case debits && credits:
			return "debits and credits"
		case debits:
			return "debits"
		}
		return "credits"
	}
	switch c := c.GetCommand().(type) {
	case *corev1.PendingCommand_OpenAccount:
		var text strings.Builder
		text.WriteString("open a " + c.OpenAccount.GetProductCode() + " of " + c.OpenAccount.GetEntityCode() + " for party " + c.OpenAccount.GetPartyId())
		for i, s := range c.OpenAccount.GetSigners() {
			text.WriteString(map[bool]string{true: ", signed by ", false: ", "}[i == 0] + s.GetPartyId() + " as " + className(s.GetSigningClass()))
		}
		if rule := c.OpenAccount.GetSigningRule(); len(rule) > 0 {
			text.WriteString(", signing rule " + u.rule(rule))
		}
		return text.String()
	case *corev1.PendingCommand_CreateEntity:
		m := c.CreateEntity
		return "create the entity " + m.GetCode() + ": " + m.GetName() + ", " + m.GetCountry() + ", functional currency " +
			m.GetFunctionalCurrency() + ", bank code " + m.GetBankCode() + ", " + strconv.Itoa(int(m.GetAccountDigits())) + " digits"
	case *corev1.PendingCommand_UnblockAccount:
		return "lift the block on " + which(c.UnblockAccount.GetDebits(), c.UnblockAccount.GetCredits())
	case *corev1.PendingCommand_FreezeAccount:
		return "freeze the account" + map[bool]string{true: ", authority reference " + c.FreezeAccount.GetAuthorityRef()}[c.FreezeAccount.GetAuthorityRef() != ""]
	case *corev1.PendingCommand_UnfreezeAccount:
		return "lift the freeze"
	case *corev1.PendingCommand_SetOverdraftLimit:
		return "overdraft limit " + u.withCode(c.SetOverdraftLimit.GetLimit())
	case *corev1.PendingCommand_PostManualAdjustment:
		m := c.PostManualAdjustment
		return "adjustment: " + direction(m.GetDirection()) + " " + u.withCode(m.GetAmount()) + ", reason " + m.GetReasonCode() + ", document " + m.GetDocumentRef()
	case *corev1.PendingCommand_SetPartyRole:
		if c.SetPartyRole.GetRemove() {
			return "remove party " + c.SetPartyRole.GetPartyId()
		}
		return "party " + c.SetPartyRole.GetPartyId() + " as " + role(c.SetPartyRole.GetRole()) + signsAs(c.SetPartyRole.GetSigningClass())
	case *corev1.PendingCommand_SetSigningRule:
		return "signing rule " + u.rule(c.SetSigningRule.GetClauses())
	case *corev1.PendingCommand_CloseAccount:
		return "close the account"
	case *corev1.PendingCommand_MoveIdentifier:
		return "move " + c.MoveIdentifier.GetType() + " " + c.MoveIdentifier.GetValue() + " to this account"
	case *corev1.PendingCommand_ClearSuspenseItem:
		if c.ClearSuspenseItem.GetReturnToSender() {
			return "send suspense item " + c.ClearSuspenseItem.GetItemId() + " back"
		}
		if c.ClearSuspenseItem.GetFreezeOnAccountId() != "" {
			return "apply suspense item " + c.ClearSuspenseItem.GetItemId() + " to this account, frozen"
		}
		return "apply suspense item " + c.ClearSuspenseItem.GetItemId() + " to this account"
	case *corev1.PendingCommand_SetHookPolicy:
		m := c.SetHookPolicy
		if m.GetMode() == corev1.HookMode_HOOK_MODE_OFF {
			return "no pre-commit hook for " + m.GetTypeCode()
		}
		return "pre-commit hook for " + m.GetTypeCode() + ": " + hookMode(m.GetMode()) + " after " + strconv.Itoa(int(m.GetTimeoutMs())) + " ms"
	}
	return ""
}

func role(r corev1.PartyRole) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(r.String(), "PARTY_ROLE_")), "_", " ")
}

// roles are the values of the party form: a role of Core's API, or remove.
var roles = []corev1.PartyRole{
	corev1.PartyRole_PARTY_ROLE_OWNER, corev1.PartyRole_PARTY_ROLE_JOINT_HOLDER,
	corev1.PartyRole_PARTY_ROLE_SIGNATORY, corev1.PartyRole_PARTY_ROLE_BENEFICIARY,
}
