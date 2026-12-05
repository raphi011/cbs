package e2e

// The code of the integrators' guides (gateway/internal/devdocs/guides).
// Each region from "// sample: name" to "// sample end" is shown in a guide:
// `make gen` copies it there. The tests here run that code against the real
// services, so a sample that stops working fails here, and a guide that
// names a region that is gone fails in devdocs.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	gatewayv1 "github.com/raphi011/cbs/api/gen/cbs/gateway/v1"
	"github.com/raphi011/cbs/api/gen/cbs/gateway/v1/gatewayv1connect"
	portsv1 "github.com/raphi011/cbs/api/gen/cbs/ports/v1"
	"github.com/raphi011/cbs/api/gen/cbs/ports/v1/portsv1connect"
	coreapp "github.com/raphi011/cbs/core/app"
	"github.com/raphi011/cbs/devstack"
	"github.com/raphi011/cbs/gateway/gatewaytest"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/mtls"
)

// sample: token
// signInAt gets a bearer token for Core from the identity provider. The Dex
// of `make run` takes a user's password (the OAuth password grant); a
// tenant's own provider has its own sign-in, and the token is used the same.
func signInAt(issuer, clientID, clientSecret, user, password string) (string, error) {
	form := url.Values{"grant_type": {"password"}, "scope": {"openid email"}, "username": {user}, "password": {password}}
	req, err := http.NewRequest(http.MethodPost, issuer+"/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(clientID, clientSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		IDToken string `json:"id_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil || answer.IDToken == "" {
		return "", fmt.Errorf("sign in: HTTP %d: %v", resp.StatusCode, err)
	}
	return answer.IDToken, nil
}

// sample end

// sample: client
// bearer sends the token with every call.
func bearer(token string) connect.Interceptor {
	return connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", "Bearer "+token)
			return next(ctx, req)
		}
	})
}

// coreClient is a client of Core's API as the user of the token.
func coreClient(coreURL, token string) corev1connect.CoreServiceClient {
	return corev1connect.NewCoreServiceClient(http.DefaultClient, coreURL, connect.WithInterceptors(bearer(token)))
}

// commandMeta is what every command carries: a key that is new for each
// command, and when it was first sent. A retry sends both unchanged.
func commandMeta(key string) *corev1.CommandMeta {
	return &corev1.CommandMeta{IdempotencyKey: key, IssuedAt: timestamppb.Now()}
}

// sample end

// quickstart opens an account for a new party, deposits 100.00 EUR and
// reads the balance.
func quickstart(ctx context.Context, maker, checker corev1connect.CoreServiceClient, partyID string) (accountID string, balance *corev1.Balance, err error) {
	// sample: open-account
	// The party is a natural person whose identity the bank has checked.
	_, err = maker.SetPartyStatus(ctx, connect.NewRequest(&corev1.SetPartyStatusRequest{
		Meta: commandMeta("verify-" + partyID), PartyId: partyID,
		Kind: corev1.PartyKind_PARTY_KIND_NATURAL, Status: corev1.PartyStatus_PARTY_STATUS_VERIFIED,
	}))
	if err != nil {
		return "", nil, err
	}
	// Opening an account needs two people: the maker's call records an
	// approval and changes nothing else...
	opened, err := maker.OpenAccount(ctx, connect.NewRequest(&corev1.OpenAccountRequest{
		Meta: commandMeta("open-" + partyID), ProductCode: "current_account", EntityCode: "MAIN", PartyId: partyID,
	}))
	if err != nil {
		return "", nil, err
	}
	if opened.Msg.RejectionReason != "" {
		return "", nil, fmt.Errorf("open account: %s", opened.Msg.RejectionReason)
	}
	// ...and the checker's approval opens it.
	approved, err := checker.Approve(ctx, connect.NewRequest(&corev1.ApproveRequest{
		Meta: commandMeta("approve-" + partyID), ApprovalId: opened.Msg.ApprovalId,
	}))
	if err != nil {
		return "", nil, err
	}
	if approved.Msg.RejectionReason != "" {
		return "", nil, fmt.Errorf("approve: %s", approved.Msg.RejectionReason)
	}
	accountID = approved.Msg.AccountId
	// sample end

	// sample: deposit
	// 100.00 EUR: amounts are integers in the asset's smallest unit.
	posted, err := maker.PostTransaction(ctx, connect.NewRequest(&corev1.PostTransactionRequest{
		Meta: commandMeta("deposit-" + partyID), TypeCode: "DEPOSIT", AccountId: accountID, Amount: "10000",
	}))
	if err != nil {
		return "", nil, err
	}
	if posted.Msg.RejectionReason != "" {
		return "", nil, fmt.Errorf("deposit: %s", posted.Msg.RejectionReason)
	}
	read, err := maker.GetBalance(ctx, connect.NewRequest(&corev1.GetBalanceRequest{AccountId: accountID}))
	if err != nil {
		return "", nil, err
	}
	fmt.Println("booked", read.Msg.Balance.Booked, "available", read.Msg.Balance.Available)
	// sample end
	return accountID, read.Msg.Balance, nil
}

// The quickstart's code opens an account and books a deposit on it.
func TestGuideQuickstart(t *testing.T) {
	e := newEnv(t, wallClock)
	clients := map[string]corev1connect.CoreServiceClient{}
	for _, user := range []string{devstack.Maker, devstack.Checker} {
		token, err := signInAt(devstack.Issuer, devstack.ClientID, devstack.ClientSecret, user, devstack.Password)
		if err != nil {
			t.Fatal(err)
		}
		clients[user] = coreClient("http://"+e.core.Addr(), token)
	}
	account, balance, err := quickstart(ctx, clients[devstack.Maker], clients[devstack.Checker], "party-quickstart")
	if err != nil {
		t.Fatal(err)
	}
	if balance.Booked != "10000" || balance.Available != "10000" {
		t.Errorf("balance: %v", balance)
	}
	entries := e.entries(account)
	if len(entries) != 1 || entries[0].Amount != "10000" || entries[0].Direction != corev1.Direction_DIRECTION_CREDIT {
		t.Errorf("entries: %v", entries)
	}
	e.wantPostings("deposit", entries[0].TransactionId, "DEPOSIT: cash_clearing D 10000, customer C 10000")
}

// sample: retry
// post sends a transaction and, when no answer comes, sends the same
// request again: the same key and the same issued_at. Core executes it once
// and answers every repeat with the response it stored.
func post(ctx context.Context, core corev1connect.CoreServiceClient, req *corev1.PostTransactionRequest) (*corev1.PostTransactionResponse, error) {
	for attempt := 1; ; attempt++ {
		resp, err := core.PostTransaction(ctx, connect.NewRequest(req))
		code := connect.CodeOf(err)
		switch {
		case err == nil:
			return resp.Msg, nil
		case (code == connect.CodeUnavailable || code == connect.CodeDeadlineExceeded) && attempt < 5:
			time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
		default:
			return nil, err
		}
	}
}

// sample end

// withdraw takes amount off the account and says what came of it.
func withdraw(ctx context.Context, core corev1connect.CoreServiceClient, accountID, key, amount string) (string, error) {
	// sample: outcome
	resp, err := post(ctx, core, &corev1.PostTransactionRequest{
		Meta: commandMeta(key), TypeCode: "WITHDRAWAL", AccountId: accountID, Amount: amount,
	})
	switch {
	case connect.CodeOf(err) == connect.CodeAlreadyExists:
		// The key was used before, for another command or another payload.
		return "", fmt.Errorf("a key used twice: %w", err)
	case err != nil:
		// Not executed: a malformed request, a role that may not call it,
		// or Core unreachable after every retry.
		return "", err
	case resp.RejectionReason != "":
		// Executed and refused, such as insufficient_funds. The refusal is
		// stored: the same request again answers the same.
		return "refused: " + resp.RejectionReason, nil
	}
	return "booked as " + resp.TransactionId, nil
	// sample end
}

// loseFirstAnswer delivers the first request and loses its answer, as a
// connection that breaks after the server committed.
type loseFirstAnswer struct{ lost atomic.Bool }

func (l *loseFirstAnswer) Do(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultClient.Do(req)
	if err == nil && l.lost.CompareAndSwap(false, true) {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return nil, errors.New("connection reset")
	}
	return resp, err
}

// The idempotency guide's code: a deposit whose answer is lost is sent
// again and booked once; a refusal is an answer; a key used for another
// payload is an error.
func TestGuideIdempotency(t *testing.T) {
	e := newEnv(t, wallClock)
	account := e.open()
	token, _ := signIn(t, devstack.Maker)
	lossy := corev1connect.NewCoreServiceClient(&loseFirstAnswer{}, "http://"+e.core.Addr(), connect.WithInterceptors(bearer(token)))

	deposit := &corev1.PostTransactionRequest{Meta: commandMeta("deposit-1"), TypeCode: "DEPOSIT", AccountId: account, Amount: "2500"}
	resp, err := post(ctx, lossy, deposit)
	if err != nil || resp.RejectionReason != "" {
		t.Fatalf("deposit with its first answer lost: %v %v", resp, err)
	}
	e.wantBooked(account, "2500")
	if n := len(e.entries(account)); n != 1 {
		t.Errorf("%d entries, want 1", n)
	}
	e.wantPostings("deposit", resp.TransactionId, "DEPOSIT: cash_clearing D 2500, customer C 2500")

	for _, c := range []struct{ key, amount, want string }{
		{"withdraw-1", "9999", "refused: insufficient_funds"},
		{"withdraw-1", "9999", "refused: insufficient_funds"}, // stored, and answered again
		{"withdraw-2", "500", "booked as "},
	} {
		if got, err := withdraw(ctx, e.c, account, c.key, c.amount); err != nil || !strings.HasPrefix(got, c.want) {
			t.Errorf("withdraw %s with %s: %q, %v; want %q", c.amount, c.key, got, err, c.want)
		}
	}
	if _, err := withdraw(ctx, e.c, account, "withdraw-2", "600"); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Errorf("a key used for another amount: %v", err)
	}
	e.wantBooked(account, "2000")
}

// sample: machine-token
// machineToken gets an access token for the Gateway's edge: the OAuth
// client-credentials grant, with the client the bank set up for the tenant.
func machineToken(issuer, clientID, clientSecret string) (string, error) {
	req, err := http.NewRequest(http.MethodPost, issuer+"/token", strings.NewReader("grant_type=client_credentials"))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(clientID, clientSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil || answer.AccessToken == "" {
		return "", fmt.Errorf("token: HTTP %d: %v", resp.StatusCode, err)
	}
	return answer.AccessToken, nil
}

// sample end

// addEndpoint registers the URL the tenant's events are sent to and returns
// the key the deliveries are signed with.
func addEndpoint(ctx context.Context, edgeURL, token, receiverURL string) (ed25519.PublicKey, error) {
	// sample: add-endpoint
	webhooks := gatewayv1connect.NewWebhookServiceClient(http.DefaultClient, edgeURL, connect.WithInterceptors(bearer(token)))
	added, err := webhooks.AddEndpoint(ctx, connect.NewRequest(&gatewayv1.AddEndpointRequest{Url: receiverURL}))
	if err != nil {
		return nil, err
	}
	// Keep the public key with the endpoint's id: the receiver verifies every
	// delivery with it. ListEndpoints gives it again.
	publicKey := ed25519.PublicKey(added.Msg.PublicKey)
	// sample end
	return publicKey, nil
}

// sample: receive
// receiver takes the deliveries of one endpoint. It answers 2xx only for an
// event it has stored: any other answer is a failed attempt, and the
// Gateway sends the event again later.
func receiver(publicKey ed25519.PublicKey, store func(*eventsv1.Event) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "unreadable body", http.StatusBadRequest)
			return
		}
		if !verify(publicKey, r.Header, body, time.Now()) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		// Fields that are new since this receiver was built are skipped.
		var event eventsv1.Event
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &event); err != nil {
			http.Error(w, "not an event", http.StatusBadRequest)
			return
		}
		// An event can arrive twice: store keeps the first of each event_id.
		if err := store(&event); err != nil {
			http.Error(w, "not stored", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// verify checks a delivery: an Ed25519 signature over
// "<Webhook-Id>.<Webhook-Timestamp>.<body>", and a timestamp of the last
// five minutes, so that a delivery that is recorded and sent again later is
// refused.
func verify(publicKey ed25519.PublicKey, h http.Header, body []byte, now time.Time) bool {
	seconds, err := strconv.ParseInt(h.Get("Webhook-Timestamp"), 10, 64)
	if err != nil || now.Sub(time.Unix(seconds, 0)).Abs() > 5*time.Minute {
		return false
	}
	encoded, ok := strings.CutPrefix(h.Get("Webhook-Signature"), "v1a,")
	signature, err := base64.StdEncoding.DecodeString(encoded)
	signed := h.Get("Webhook-Id") + "." + h.Get("Webhook-Timestamp") + "." + string(body)
	return ok && err == nil && ed25519.Verify(publicKey, []byte(signed), signature)
}

// sample end

// edge is the gateway binary's edge against the env's Gateway database,
// with the machine client channel-a as a credential of the env's tenant
// that has every scope.
type edge struct {
	url        string
	wrapperKey string // the file of the key that wraps the endpoints' signing keys
}

func startEdge(e *env) edge {
	t := e.t
	t.Helper()
	database := e.gatewayDatabase()
	dir := t.TempDir()
	ed := edge{wrapperKey: filepath.Join(dir, "wrapping.key")}
	if err := os.WriteFile(ed.wrapperKey, []byte(strings.Repeat("ab", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := gatewayBinary(t)
	_, subject, err := devstack.ClientToken(devstack.ChannelID, devstack.ChannelSecret)
	if err != nil {
		t.Fatal(err)
	}
	admin := exec.Command(bin, "admin", "add-credential", e.tenant.String(), subject, devstack.EdgeScopes)
	admin.Env = append(os.Environ(), "GATEWAY_OWNER_DSN="+gatewaytest.DSN(database, "gateway_owner"))
	if out, err := admin.CombinedOutput(); err != nil {
		t.Fatalf("add the credential: %v\n%s", err, out)
	}
	addr := freeAddr(t)
	ed.url = "http://" + addr
	serveBinary(t, "edge", exec.Command(bin, "edge", "-addr", addr, "-oidc-issuer", devstack.Issuer, "-allow-private-endpoints"),
		"GATEWAY_APP_DSN="+gatewaytest.DSN(database, "gateway_app"), "GATEWAY_WRAPPING_KEY_FILE="+ed.wrapperKey)
	eventually(t, "the edge listening", func() bool {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
	return ed
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

// serveBinary starts cmd with env on top of this process's environment and
// kills it when the test ends, showing its log if the test failed.
func serveBinary(t *testing.T, name string, cmd *exec.Cmd, env ...string) {
	t.Helper()
	var stderr bytes.Buffer
	cmd.Env = append(append(os.Environ(), "OTEL_EXPORTER_OTLP_ENDPOINT="), env...)
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("the log of %s:\n%s", name, stderr.String())
		}
	})
}

// The webhooks guide's code: an endpoint added at the edge gets the
// tenant's events, signed, and the receiver verifies and stores them.
func TestGuideWebhooks(t *testing.T) {
	e := newEnv(t, wallClock)
	startGateway(e)
	deleteTopics(t, "cbs."+e.tenant.String()+".events", "cbs."+e.tenant.String()+".events.restricted")
	ed := startEdge(e)
	database := e.gatewayDatabase()
	serveBinary(t, "webhooks", exec.Command(gatewayBinary(t), "webhooks", "-brokers", broker, "-allow-private-endpoints",
		"-group", "cbs-webhooks-"+database, "-metadata-interval", "500ms", "-schedule", "200ms,500ms,1s"),
		"GATEWAY_APP_DSN="+gatewaytest.DSN(database, "gateway_app"), "GATEWAY_WRAPPING_KEY_FILE="+ed.wrapperKey)

	var mu sync.Mutex
	stored := map[string]*eventsv1.Event{}
	store := func(ev *eventsv1.Event) error {
		mu.Lock()
		defer mu.Unlock()
		if _, ok := stored[ev.EventId]; !ok {
			stored[ev.EventId] = ev
		}
		return nil
	}
	var publicKey atomic.Pointer[ed25519.PublicKey]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if k := publicKey.Load(); k != nil {
			receiver(*k, store).ServeHTTP(w, r)
			return
		}
		http.Error(w, "no key yet", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)

	token, err := machineToken(devstack.Issuer, devstack.ChannelID, devstack.ChannelSecret)
	if err != nil {
		t.Fatal(err)
	}
	key, err := addEndpoint(ctx, ed.url, token, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	publicKey.Store(&key)

	account := e.open()
	eventually(t, "account.opened delivered", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range stored {
			if ev.Type == "account.opened" && ev.AggregateId == account && ev.TenantId == e.tenant.String() {
				return true
			}
		}
		return false
	})

	// What verify refuses: another body, another key, an old timestamp.
	body := []byte(`{"eventId":"1"}`)
	h := http.Header{"Webhook-Id": {"1"}, "Webhook-Timestamp": {strconv.FormatInt(time.Now().Unix(), 10)}}
	other, signer, _ := ed25519.GenerateKey(nil)
	h.Set("Webhook-Signature", "v1a,"+base64.StdEncoding.EncodeToString(ed25519.Sign(signer, []byte("1."+h.Get("Webhook-Timestamp")+"."+string(body)))))
	if !verify(other, h, body, time.Now()) {
		t.Fatal("verify refuses a delivery signed right")
	}
	for name, check := range map[string]bool{
		"another body":     verify(other, h, []byte(`{"eventId":"2"}`), time.Now()),
		"another key":      verify(key, h, body, time.Now()),
		"an old timestamp": verify(other, h, body, time.Now().Add(6*time.Minute)),
	} {
		if check {
			t.Errorf("verify takes a delivery with %s", name)
		}
	}
}

// The site is served by the edge without a credential; the API beside it
// still needs one.
func TestDocsSite(t *testing.T) {
	e := newEnv(t)
	ed := startEdge(e)
	for _, path := range []string{"/docs/", "/docs/reference", "/docs/openapi.yaml", "/docs/scalar.js", "/docs/guides/quickstart"} {
		resp, err := http.Get(ed.url + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: %s", path, resp.Status)
		}
	}
	anonymous := gatewayv1connect.NewWebhookServiceClient(http.DefaultClient, ed.url)
	if code := codeOf(anonymous.ListEndpoints, &gatewayv1.ListEndpointsRequest{}); code != connect.CodeUnauthenticated {
		t.Errorf("ListEndpoints without a token: %v", code)
	}
}

// sample: hook
// screening is a pre-commit hook. It vetoes a payment from or to a denied
// name and allows the rest. Core asks again with the same decision_key
// after a crash; the answer depends on the request alone, so it is the
// same, and a hook that opens a case opens it once per decision_key.
type screening struct{ denied map[string]bool }

func (s screening) PreCommit(_ context.Context, req *connect.Request[portsv1.PreCommitRequest]) (*connect.Response[portsv1.PreCommitResponse], error) {
	if s.denied[strings.ToLower(strings.TrimSpace(req.Msg.CounterpartyName))] {
		return connect.NewResponse(&portsv1.PreCommitResponse{
			Verdict: portsv1.Verdict_VERDICT_VETO, Reason: "sanctions_match", Reference: "case-" + req.Msg.DecisionKey,
		}), nil
	}
	return connect.NewResponse(&portsv1.PreCommitResponse{Verdict: portsv1.Verdict_VERDICT_ALLOW}), nil
}

// sample end

// sample: hook-serve
// serveHook serves the hook to Core over mutual TLS: only a caller with a
// certificate of the bank's CA is answered.
func serveHook(listener net.Listener, hook portsv1connect.HookServiceHandler, certificate tls.Certificate, bankCA *x509.CertPool) error {
	mux := http.NewServeMux()
	mux.Handle(portsv1connect.NewHookServiceHandler(hook))
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{certificate}, ClientCAs: bankCA,
			ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS13,
		},
	}
	return server.ServeTLS(listener, "", "")
}

// sample end

// The hook guide's code: Core asks the hook before the Ledger, a veto
// rejects the payment and books nothing, an allow books it.
func TestGuideHook(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, func(cfg *coreapp.Config) {
		core := mtls.DevFiles(filepath.Dir(cfg.ServiceTLS.CA), "core")
		cfg.HookURL, cfg.HookTLS = "https://"+listener.Addr().String(), &core
	})
	files := mtls.DevFiles(e.certs, "gateway")
	certificate, err := tls.LoadX509KeyPair(files.Cert, files.Key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(files.CA)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	served := make(chan error, 1)
	go func() {
		served <- serveHook(listener, screening{denied: map[string]bool{"mallory sanctioned": true}}, certificate, pool)
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		if err := <-served; !errors.Is(err, net.ErrClosed) {
			t.Errorf("serve the hook: %v", err)
		}
	})

	account := e.open()
	e.hookPolicy(coreapp.TypeDeposit, corev1.HookMode_HOOK_MODE_FAIL_CLOSED, 5000)
	deposit := func(counterparty string) *corev1.PostTransactionResponse {
		req := e.post(coreapp.TypeDeposit, account, "100")
		req.Details = &corev1.PaymentDetails{CounterpartyName: counterparty}
		return call(t, e.c.PostTransaction, req)
	}
	if resp := deposit(" Mallory Sanctioned"); resp.RejectionReason != "screening_vetoed" || resp.TransactionId != "" {
		t.Errorf("a payment from a denied name: %v", resp)
	}
	allowed := deposit("Alice Payer")
	if allowed.RejectionReason != "" {
		t.Fatalf("a payment from another name: %v", allowed)
	}
	e.wantPostings("allowed deposit", allowed.TransactionId, "DEPOSIT: cash_clearing D 100, customer C 100")
	e.wantBooked(account, "100")
}

// sample: consume
// consumeEvents hands each event of the tenant's topic to handle, in the
// order of its key, until ctx ends. The consumer group remembers how far
// it got: offsets are committed only once handle returned, so after a
// crash the rest is read again. Delivery is at least once: handle skips an
// event_id it has handled.
func consumeEvents(ctx context.Context, brokers []string, group, tenantID string, handle func(*eventsv1.Event) error) error {
	client, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics("cbs."+tenantID+".events"),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()), // a new group starts at the oldest event kept
		kgo.DisableAutoCommit(),
	)
	if err != nil {
		return err
	}
	defer client.Close()
	for {
		fetches := client.PollFetches(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errs := fetches.Errors(); len(errs) > 0 {
			return fmt.Errorf("fetch %s: %w", errs[0].Topic, errs[0].Err)
		}
		for _, record := range fetches.Records() {
			var event eventsv1.Event
			if err := proto.Unmarshal(record.Value, &event); err != nil {
				return fmt.Errorf("offset %d: %w", record.Offset, err)
			}
			if err := handle(&event); err != nil {
				return err
			}
		}
		if err := client.CommitRecords(ctx, fetches.Records()...); err != nil {
			return err
		}
	}
}

// sample end

// The events guide's code reads the account's events from the tenant's
// topic, in their order.
func TestGuideEvents(t *testing.T) {
	e := newEnv(t, wallClock)
	startGateway(e)
	deleteTopics(t, "cbs."+e.tenant.String()+".events", "cbs."+e.tenant.String()+".events.restricted")
	account := e.open()
	call(t, e.c.PostTransaction, e.post(coreapp.TypeDeposit, account, "700"))

	run, stop := context.WithCancel(ctx)
	defer stop()
	seen := map[string]bool{}
	var types []string
	err := consumeEvents(run, []string{broker}, "guide-"+id.New(e.clock).String(), e.tenant.String(), func(ev *eventsv1.Event) error {
		if seen[ev.EventId] || ev.AggregateId != account {
			return nil
		}
		seen[ev.EventId] = true
		types = append(types, ev.Type)
		if ev.Type == "account.identifier_assigned" {
			stop()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("consume: %v", err)
	}
	if strings.Join(types, " ") != "account.opened account.activated account.identifier_assigned" {
		t.Errorf("events of the account: %v", types)
	}
}
