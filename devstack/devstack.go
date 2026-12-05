// Package devstack builds the Ledger and Core and runs them as processes
// against the Postgres from `make up`, with one bootstrapped tenant. Core
// calls the Ledger over mutual TLS with certificates of a CA made for the
// run. It is the stack of `make run` and `make smoke`.
package devstack

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/tenant"
)

// The Dex of compose.yaml (compose/dex/config.yaml): the issuer of staff
// tokens in dev and CI, the console as its client, and its users, who all
// have the password "password".
const (
	Issuer       = "http://127.0.0.1:5556/dex"
	ClientID     = "console"
	ClientSecret = "console-dev-secret"
	ConsoleAddr  = "127.0.0.1:8082" // the one redirect address Dex accepts
	// A second client, for the test that Core refuses a token made out to it.
	OtherClientID, OtherClientSecret = "not-console", "not-console-dev-secret"

	Maker    = "maker@example.com"
	Checker  = "checker@example.com"
	Outsider = "outsider@example.com" // can sign in, has no role in Core
	// The maker and the checker of `make smoke`: a smoke run does not take
	// Maker and Checker away from the tenant of a `make run` before it.
	Demo        = "demo@example.com"
	DemoChecker = "demo-checker@example.com"
	Password    = "password"
)

// Token signs a dev user in at Dex without a browser (the password grant)
// and returns the ID token and its subject, which Core knows the user by.
func Token(email string) (token, subject string, err error) {
	return TokenAs(ClientID, ClientSecret, email)
}

// TokenAs is Token through another client of Dex.
func TokenAs(clientID, clientSecret, email string) (token, subject string, err error) {
	form := url.Values{"grant_type": {"password"}, "scope": {"openid email"}, "username": {email}, "password": {Password}}
	req, _ := http.NewRequest(http.MethodPost, Issuer+"/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(clientID, clientSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("dex (is the one from `make up` running?): %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		IDToken string `json:"id_token"`
	}
	var claims struct {
		Subject string `json:"sub"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return "", "", fmt.Errorf("dex: token for %s: HTTP %d: %w", email, resp.StatusCode, err)
	}
	// The subject is read without checking the signature: Core checks it.
	if part := strings.Split(answer.IDToken, "."); len(part) == 3 {
		payload, _ := base64.RawURLEncoding.DecodeString(part[1])
		_ = json.Unmarshal(payload, &claims)
	}
	if claims.Subject == "" {
		return "", "", fmt.Errorf("dex: no ID token for %s: HTTP %d", email, resp.StatusCode)
	}
	return answer.IDToken, claims.Subject, nil
}

// Call sends a request to Core's API as JSON, with the token of a member of
// staff, and returns the fields of the answer.
func Call(coreAddr, token, method string, request map[string]any) (map[string]any, error) {
	body, _ := json.Marshal(request)
	req, _ := http.NewRequest(http.MethodPost, "http://"+coreAddr+"/cbs.core.v1.CoreService/"+method, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if resp.StatusCode != http.StatusOK || json.Unmarshal(text, &fields) != nil {
		return nil, fmt.Errorf("%s: HTTP %d: %s", method, resp.StatusCode, text)
	}
	return fields, nil
}

// OpenAccount opens a current account of the entity MAIN for a party that
// it verifies first: the maker asks, the checker approves. The idempotency
// keys start with key. It returns the account, which is active.
func OpenAccount(coreAddr, maker, checker, partyID, key string) (map[string]any, error) {
	meta := func(step string) map[string]any {
		return map[string]any{"idempotencyKey": key + "-" + step, "issuedAt": time.Now().UTC().Format(time.RFC3339Nano)}
	}
	if _, err := Call(coreAddr, maker, "SetPartyStatus", map[string]any{"meta": meta("verify"), "partyId": partyID, "kind": "PARTY_KIND_NATURAL", "status": "PARTY_STATUS_VERIFIED"}); err != nil {
		return nil, err
	}
	requested, err := Call(coreAddr, maker, "OpenAccount", map[string]any{"meta": meta("open"), "productCode": "current_account", "entityCode": "MAIN", "partyId": partyID})
	if err != nil {
		return nil, err
	}
	opened, err := Call(coreAddr, checker, "Approve", map[string]any{"meta": meta("approve"), "approvalId": requested["approvalId"]})
	if err != nil {
		return nil, err
	}
	shown, err := Call(coreAddr, maker, "GetAccount", map[string]any{"accountId": opened["accountId"]})
	if err != nil {
		return nil, err
	}
	account, _ := shown["account"].(map[string]any)
	if account["status"] != "active" {
		return nil, fmt.Errorf("the account is %v, want active", account["status"])
	}
	return account, nil
}

// The machine clients of Dex, for the Gateway's edge.
const (
	ChannelID, ChannelSecret           = "channel-a", "channel-a-dev-secret"
	OtherChannelID, OtherChannelSecret = "channel-b", "channel-b-dev-secret"
)

// ClientToken is a machine's access token from Dex (the client-credentials
// grant) and its subject, which the Gateway's edge knows the credential by.
func ClientToken(clientID, clientSecret string) (token, subject string, err error) {
	req, _ := http.NewRequest(http.MethodPost, Issuer+"/token", strings.NewReader("grant_type=client_credentials"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(clientID, clientSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("dex (is the one from `make up` running?): %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		AccessToken string `json:"access_token"`
	}
	var claims struct {
		Subject string `json:"sub"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return "", "", fmt.Errorf("dex: token for client %s: HTTP %d: %w", clientID, resp.StatusCode, err)
	}
	// Read without checking the signature: the edge checks it.
	if part := strings.Split(answer.AccessToken, "."); len(part) == 3 {
		payload, _ := base64.RawURLEncoding.DecodeString(part[1])
		_ = json.Unmarshal(payload, &claims)
	}
	if claims.Subject == "" {
		return "", "", fmt.Errorf("dex: no access token for client %s: HTTP %d (a Dex from before step 3, chunk 4? `make up`)", clientID, resp.StatusCode)
	}
	return answer.AccessToken, claims.Subject, nil
}

// What the platform's services may do at Core's listener for them: the
// Gateway's rail adapter with the type codes it books, and the
// synthetic-tenant check, and the sandbox page for the scale it shows amounts in.
const (
	ServiceAllow     = "gateway=ResolveIdentifier,ListEntities,PostTransaction,PostInternalTransaction,CreateHold,CaptureHold,ReleaseHold,OpenSuspenseItem;synthetic=PostTransaction;sandbox=ListAssets;onboarding=SetPartyStatus,OpenAccount"
	ServiceTypeCodes = "gateway=SIMRAIL_;synthetic=DEPOSIT,WITHDRAWAL"
)

// Stack is a running Ledger and Core. Stop ends them.
type Stack struct {
	CoreAddr string
	// ServiceAddr is Core's listener for the platform's services: the
	// Gateway's rail adapter, with a certificate of the run's CA.
	ServiceAddr string
	TenantID    string // bootstrapped at both services

	dir    string // binaries, the root key and the roots; removed by Stop
	env    []string
	stderr io.Writer         // of the services
	ledger string            // the Ledger's binary
	dsn    map[string]string // by the name of its variable
	stops  []func()

	startLedger func() (stop func(), err error)
	stopLedger  func()
	startHooks  func() (stop func(), err error)
	stopHooks   func()

	gatewayBinary string // set by gateway
}

func Step(what string) { fmt.Println("== " + what) }

func randomHex() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// freeAddr takes a port and gives it back, for a server started next.
func freeAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String(), nil
}

func (s *Stack) command(name string, args ...string) *exec.Cmd {
	c := exec.Command(name, args...)
	c.Env, c.Stderr = s.env, s.stderr
	return c
}

// Build compiles a main package of this module and returns the binary.
func (s *Stack) Build(pkg string) (string, error) {
	binary := filepath.Join(s.dir, filepath.Base(pkg))
	return binary, s.command("go", "build", "-o", binary, pkg).Run()
}

// Serve starts a service, waits until it listens on addr, and leaves it
// running until Stop. A service with no addr listens nowhere.
func (s *Stack) Serve(addr, binary string, args ...string) error {
	_, err := s.serve(addr, binary, args...)
	return err
}

// serve is Serve, and returns what stops the service before Stop does.
func (s *Stack) serve(addr, binary string, args ...string) (stop func(), err error) {
	c := s.command(binary, args...)
	if err := c.Start(); err != nil {
		return nil, err
	}
	exited := make(chan error, 1)
	go func() { exited <- c.Wait() }()
	stop = sync.OnceFunc(func() {
		_ = c.Process.Signal(syscall.SIGTERM)
		if err := <-exited; err != nil {
			fmt.Fprintf(os.Stderr, "%s did not stop cleanly: %v\n", binary, err)
		}
	})
	if addr == "" {
		s.stops = append(s.stops, stop)
		return stop, nil
	}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if conn, err := net.Dial("tcp", addr); err == nil {
			_ = conn.Close()
			s.stops = append(s.stops, stop)
			return stop, nil
		}
		if time.Now().After(deadline) {
			stop()
			return nil, fmt.Errorf("%s did not start listening", binary)
		}
	}
}

// StopLedger ends the Ledger, and StartLedger serves it again on the same
// address: an outage, to see what Core does without an answer.
func (s *Stack) StopLedger() { s.stopLedger() }

func (s *Stack) StartLedger() (err error) {
	s.stopLedger, err = s.startLedger()
	return err
}

// Relay starts the gateway's relay to the broker of `make up`. It publishes
// what is committed from here on: the replication slots are dropped before
// it starts and after it stops, so a stack that is not running keeps no log
// back, and no run reads what an earlier one sealed with its own key. The
// tenant's topics go when it stops too: each run has a new tenant, and the
// broker of `make up` has room for the partitions of about eight.
func (s *Stack) Relay() error {
	gateway, err := s.gateway() // migrated: the relay reads its publication
	if err != nil {
		return err
	}
	dropSlots := func() error {
		for _, name := range []string{"GATEWAY_LEDGER_RELAY_DSN", "GATEWAY_CORE_RELAY_DSN", "GATEWAY_RELAY_DSN"} {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, err := pgx.Connect(ctx, s.dsn[name])
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			_, err = conn.Exec(ctx, "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE database = current_database()")
			_ = conn.Close(ctx)
			if err != nil {
				return fmt.Errorf("%s: drop the replication slot (another `make run`?): %w", name, err)
			}
		}
		return nil
	}
	if err := dropSlots(); err != nil {
		return err
	}
	s.stops = append(s.stops, func() {
		if err := dropSlots(); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		if err := s.deleteTopics(); err != nil {
			fmt.Fprintln(os.Stderr, "delete the tenant's topics:", err)
		}
	})
	if err := s.Serve("", gateway, "relay"); err != nil {
		return err
	}
	return WaitRelay(s.dsn["GATEWAY_LEDGER_RELAY_DSN"], s.dsn["GATEWAY_CORE_RELAY_DSN"], s.dsn["GATEWAY_RELAY_DSN"])
}

// WaitRelay returns once a relay reads the log of each database: what is
// committed from then on is published.
func WaitRelay(dsns ...string) error {
	for _, dsn := range dsns {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close(ctx) }()
		for active := false; !active; time.Sleep(100 * time.Millisecond) {
			err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_replication_slots WHERE database = current_database() AND active)").Scan(&active)
			if err != nil {
				return fmt.Errorf("the relay did not start reading %s: %w", conn.Config().Database, err)
			}
		}
	}
	return nil
}

// SimRailAddr is where SimRail serves the simulated scheme.
const SimRailAddr = "127.0.0.1:8084"

// SimRailAsset is the code of the asset the simulated rail is in.
const SimRailAsset = "EUR"

// gateway builds the Gateway's binary and migrates its database, once.
func (s *Stack) gateway() (string, error) {
	if s.gatewayBinary != "" {
		return s.gatewayBinary, nil
	}
	gateway, err := s.Build("./gateway/cmd/gateway")
	if err != nil {
		return "", err
	}
	if err := s.command(gateway, "maintain").Run(); err != nil {
		return "", fmt.Errorf("gateway maintain: %w", err)
	}
	s.gatewayBinary = gateway
	return gateway, nil
}

// Gateway runs a command of the Gateway's binary and returns what it printed.
func (s *Stack) Gateway(args ...string) (string, error) {
	gateway, err := s.gateway()
	if err != nil {
		return "", err
	}
	out, err := s.command(gateway, args...).Output()
	return strings.TrimSpace(string(out)), err
}

// AddEndpoint registers an endpoint of the stack's tenant at an http or
// private address and returns its id, the id of its signing key and the
// key's public half in base64.
func (s *Stack) AddEndpoint(url string) (endpointID, keyID, publicKey string, err error) {
	printed, err := s.Gateway("admin", "add-endpoint", "-allow-private-endpoints", s.TenantID, url)
	if err != nil {
		return "", "", "", err
	}
	return EndpointFields(printed)
}

// EndpointFields splits what `gateway admin add-endpoint` prints.
func EndpointFields(printed string) (endpointID, keyID, publicKey string, err error) {
	f := strings.Fields(printed)
	if len(f) != 3 {
		return "", "", "", fmt.Errorf("gateway admin add-endpoint printed %q, want the endpoint's id, its key's id and the public key", printed)
	}
	return f[0], f[1], f[2], nil
}

// SimRail starts the simulated rail against Core's listener for services.
// It needs Relay: Core's events tell it of cleared suspense items.
func (s *Stack) SimRail() error {
	gateway, err := s.gateway()
	if err != nil {
		return err
	}
	return s.Serve(SimRailAddr, gateway, "simrail", "-addr", SimRailAddr, "-asset", SimRailAsset)
}

// AssetScale asks Core for the scale of an asset of the stack's tenant
// (C159), as the sandbox with a certificate of its own.
func (s *Stack) AssetScale(code string) (int, error) {
	core, err := s.coreService("sandbox")
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	list, err := core.ListAssets(ctx, connect.NewRequest(&corev1.ListAssetsRequest{}))
	if err != nil {
		return 0, fmt.Errorf("core ListAssets: %w", err)
	}
	for _, a := range list.Msg.Assets {
		if a.Code == code {
			return int(a.Scale), nil
		}
	}
	return 0, fmt.Errorf("the tenant has no asset %s", code)
}

// coreService is a client of Core's listener for services with the
// certificate of name, for the stack's tenant.
func (s *Stack) coreService(name string) (corev1connect.CoreServiceClient, error) {
	tlsConfig, err := mtls.DevFiles(s.dir, name).Client()
	if err != nil {
		return nil, err
	}
	return corev1connect.NewCoreServiceClient(&http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}}, "https://"+s.ServiceAddr,
		connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				req.Header().Set(tenant.Header, s.TenantID)
				return next(ctx, req)
			}
		}))), nil
}

// Onboard is the bank's onboarding system taking on a customer: it records
// the passed identity check and opens an account of the entity MAIN, which
// needs no checker for it: a current account for a natural person, a
// business account for a legal one, whose director it takes on too and who
// signs alone. The idempotency keys start with key. It returns the account
// and its IBAN; the account is active.
func (s *Stack) Onboard(partyID string, legal bool, key string) (accountID, iban string, err error) {
	kind, product := corev1.PartyKind_PARTY_KIND_NATURAL, "current_account"
	if legal {
		kind, product = corev1.PartyKind_PARTY_KIND_LEGAL, "business_account"
	}
	core, err := s.coreService("onboarding")
	if err != nil {
		return "", "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	meta := func(step string) *corev1.CommandMeta {
		return &corev1.CommandMeta{IdempotencyKey: key + "-" + step, IssuedAt: timestamppb.Now()}
	}
	if _, err := core.SetPartyStatus(ctx, connect.NewRequest(&corev1.SetPartyStatusRequest{
		Meta: meta("verify"), PartyId: partyID, Kind: kind, Status: corev1.PartyStatus_PARTY_STATUS_VERIFIED,
	})); err != nil {
		return "", "", fmt.Errorf("core SetPartyStatus: %w", err)
	}
	open := &corev1.OpenAccountRequest{Meta: meta("open"), ProductCode: product, EntityCode: "MAIN", PartyId: partyID}
	if legal {
		director := partyID + "-director"
		if _, err := core.SetPartyStatus(ctx, connect.NewRequest(&corev1.SetPartyStatusRequest{
			Meta: meta("verify-director"), PartyId: director, Kind: corev1.PartyKind_PARTY_KIND_NATURAL, Status: corev1.PartyStatus_PARTY_STATUS_VERIFIED,
		})); err != nil {
			return "", "", fmt.Errorf("core SetPartyStatus: %w", err)
		}
		open.Signers = []*corev1.AccountSigner{{PartyId: director, SigningClass: corev1.SigningClass_SIGNING_CLASS_A}}
		open.SigningRule = []*corev1.SigningClause{{Classes: []corev1.SigningClass{corev1.SigningClass_SIGNING_CLASS_A}, Signers: 1}}
	}
	opened, err := core.OpenAccount(ctx, connect.NewRequest(open))
	if err != nil {
		return "", "", fmt.Errorf("core OpenAccount: %w", err)
	}
	if m := opened.Msg; m.RejectionReason != "" || m.AccountId == "" || m.Iban == "" {
		return "", "", fmt.Errorf("core OpenAccount: %v, want an account opened at once", m)
	}
	return opened.Msg.AccountId, opened.Msg.Iban, nil
}

// Webhooks starts the sender of webhooks, with a wrapping key of the run
// for the endpoints' signing keys. It sends to http and to private
// addresses too, looks for a new tenant's topics every second, and parks an
// event after 35 seconds of failures instead of a day.
func (s *Stack) Webhooks() error {
	gateway, err := s.gateway()
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(s.dir, "wrapping.key"), []byte(randomHex()), 0o600); err != nil {
		return err
	}
	return s.Serve("", gateway, "webhooks", "-allow-private-endpoints", "-metadata-interval", "1s", "-schedule", "5s,10s,20s")
}

// EdgeAddr is where Edge serves the Gateway's public API and the docs.
const EdgeAddr = "127.0.0.1:8083"

// EdgeScopes are what Edge gives the machine client ChannelID.
const EdgeScopes = "webhooks:read,webhooks:write"

// Edge serves the Gateway's edge: the webhook operations and the docs for
// integrators under /docs/. It gives the machine client ChannelID the
// stack's tenant with EdgeScopes, unless the client has a credential
// already, and returns the tenant ChannelID works for. It needs Webhooks:
// the endpoints' signing keys are wrapped with its key.
//
// shortcut (G179): a subject keeps its credential for good and the Gateway's
// database outlives a run, so after the first run on a database ChannelID
// stays with that run's tenant; `make down && make up` frees it. Upgrade
// when Dex gets a client per run.
func (s *Stack) Edge() (channelTenant string, err error) {
	gateway, err := s.gateway()
	if err != nil {
		return "", err
	}
	_, subject, err := ClientToken(ChannelID, ChannelSecret)
	if err != nil {
		return "", err
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, s.dsn["GATEWAY_APP_DSN"])
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close(ctx) }()
	err = conn.QueryRow(ctx, "SELECT tenant_id::text FROM credentials WHERE subject = $1", subject).Scan(&channelTenant)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := s.Gateway("admin", "add-credential", s.TenantID, subject, EdgeScopes); err != nil {
			return "", fmt.Errorf("gateway admin add-credential: %w", err)
		}
		channelTenant, err = s.TenantID, nil
	}
	if err != nil {
		return "", err
	}
	return channelTenant, s.Serve(EdgeAddr, gateway, "edge", "-addr", EdgeAddr, "-oidc-issuer", Issuer, "-allow-private-endpoints")
}

// HooksAddr is where Hooks serves the pre-commit hooks; `make run` gives it
// to Core as -hook-url.
const HooksAddr = "127.0.0.1:8088"

// ScreeningDeny are the counterparty names the simulated screening of Hooks
// vetoes.
var ScreeningDeny = []string{"Mallory Sanctioned", "Evil Corp"}

// FraudTypes are the type codes the fraud scorer of Hooks decides on: the
// simulated rail's payment out.
const FraudTypes = "SIMRAIL_DEBIT"

// Hooks starts the hook host with the simulated screening and the fraud
// scorer, for callers with a certificate of the run's CA. StopHooks and StartHooks take it away and
// back: what Core does under fail-open and fail-closed.
func (s *Stack) Hooks() error {
	gateway, err := s.gateway()
	if err != nil {
		return err
	}
	files := mtls.DevFiles(s.dir, "gateway")
	s.startHooks = func() (func(), error) {
		return s.serve(HooksAddr, gateway, "hooks", "-addr", HooksAddr, "-tls-ca", files.CA, "-tls-cert", files.Cert, "-tls-key", files.Key,
			"-deny", strings.Join(ScreeningDeny, ","), "-fraud-types", FraudTypes, "-metadata-interval", "1s")
	}
	return s.StartHooks()
}

func (s *Stack) StopHooks() { s.stopHooks() }

func (s *Stack) StartHooks() (err error) {
	s.stopHooks, err = s.startHooks()
	return err
}

// SyntheticAddr is where Synthetic receives its webhooks.
const SyntheticAddr = "127.0.0.1:8087"

// Synthetic runs rounds of the synthetic-tenant check on an account of the
// stack's tenant, as a service with a certificate of its own, and returns
// what it printed, and an error if a round failed. The tenant needs an
// endpoint at SyntheticAddr; webhookKey is that endpoint's public key.
func (s *Stack) Synthetic(accountID, webhookKey string, rounds int) (string, error) {
	gateway, err := s.gateway()
	if err != nil {
		return "", err
	}
	files := mtls.DevFiles(s.dir, "synthetic")
	c := s.command(gateway, "synthetic", "-addr", SyntheticAddr, "-tenant", s.TenantID, "-account", accountID, "-webhook-key", webhookKey,
		"-core-tls-cert", files.Cert, "-core-tls-key", files.Key, "-rounds", fmt.Sprint(rounds), "-interval", "1s")
	c.Stderr = nil
	out, err := c.CombinedOutput()
	return string(out), err
}

// deleteTopics deletes the two topics the relay made for the stack's tenant
// (relay.Topics in the gateway), at the broker the relay writes to.
func (s *Stack) deleteTopics() error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	brokers := cmp.Or(os.Getenv("GATEWAY_BROKERS"), "localhost:19092") // the relay's default
	admin, err := kgo.NewClient(kgo.SeedBrokers(strings.Split(brokers, ",")...))
	if err != nil {
		return err
	}
	defer admin.Close()
	req := kmsg.NewPtrDeleteTopicsRequest()
	req.TimeoutMillis = 10_000
	for _, topic := range []string{"cbs." + s.TenantID + ".events", "cbs." + s.TenantID + ".events.restricted"} {
		// Redpanda deletes by Topics; TopicNames alone deletes nothing.
		rt := kmsg.NewDeleteTopicsRequestTopic()
		rt.Topic = new(topic)
		req.TopicNames, req.Topics = append(req.TopicNames, topic), append(req.Topics, rt)
	}
	resp, err := req.RequestWith(ctx, admin)
	if err != nil {
		return err
	}
	for _, t := range resp.Topics {
		// A run that published nothing has no topics.
		if err := kerr.ErrorForCode(t.ErrorCode); err != nil && !errors.Is(err, kerr.UnknownTopicOrPartition) {
			return fmt.Errorf("%s: %w", *t.Topic, err)
		}
	}
	return nil
}

// CheckLedger runs one pass of the Ledger's invariant monitor.
func (s *Stack) CheckLedger() error {
	return s.command(s.ledger, "admin", "check-invariants").Run()
}

// Stop ends the services, the last one started first.
func (s *Stack) Stop() {
	for _, v := range slices.Backward(s.stops) {
		v()
	}
	_ = os.RemoveAll(s.dir)
}

// Start migrates both databases, creates a tenant, gives the dev users in
// staff (email to role) their role in it, and serves the Ledger and Core on
// free loopback ports. A user has one tenant: the one of the last Start
// that named them. The services write their logs to stderr.
func Start(staff map[string]string, stderr io.Writer) (s *Stack, err error) {
	dir, err := os.MkdirTemp("", "cbs-dev")
	if err != nil {
		return nil, err
	}
	s = &Stack{dir: dir, env: os.Environ(), dsn: map[string]string{}, stderr: stderr}
	started := s // `return nil, err` sets s to nil before this runs
	defer func() {
		if err != nil {
			started.Stop()
		}
	}()
	keyFile := filepath.Join(dir, "root.key")
	if err := os.WriteFile(keyFile, []byte(randomHex()), 0o600); err != nil {
		return nil, err
	}
	ledgerAddr, err := freeAddr()
	if err != nil {
		return nil, err
	}
	if s.CoreAddr, err = freeAddr(); err != nil {
		return nil, err
	}
	if s.ServiceAddr, err = freeAddr(); err != nil {
		return nil, err
	}

	// The dev roles of compose/initdb, unless the environment says otherwise.
	for name, dsn := range map[string]string{
		"LEDGER_OWNER_DSN": "ledger_owner@cbs_ledger", "LEDGER_APP_DSN": "ledger_app@cbs_ledger",
		"CORE_OWNER_DSN": "core_owner@cbs_core", "CORE_APP_DSN": "core_app@cbs_core",
		"GATEWAY_LEDGER_RELAY_DSN": "ledger_relay@cbs_ledger", "GATEWAY_CORE_RELAY_DSN": "core_relay@cbs_core", "GATEWAY_RELAY_DSN": "gateway_relay@cbs_gateway",
		"GATEWAY_OWNER_DSN": "gateway_owner@cbs_gateway", "GATEWAY_APP_DSN": "gateway_app@cbs_gateway",
	} {
		if s.dsn[name] = os.Getenv(name); s.dsn[name] == "" {
			role, database, _ := strings.Cut(dsn, "@")
			s.dsn[name] = fmt.Sprintf("postgres://%[1]s:%[1]s@localhost:54329/%s?sslmode=disable", role, database)
			s.env = append(s.env, name+"="+s.dsn[name])
		}
	}
	if err := mtls.WriteDevCA(dir, 24*time.Hour, "ledger", "core", "gateway", "synthetic", "sandbox", "onboarding"); err != nil {
		return nil, err
	}
	ledgerTLS, coreTLS, gatewayTLS := mtls.DevFiles(dir, "ledger"), mtls.DevFiles(dir, "core"), mtls.DevFiles(dir, "gateway")
	s.env = append(s.env,
		"LEDGER_TLS_CA="+ledgerTLS.CA, "LEDGER_TLS_CERT="+ledgerTLS.Cert, "LEDGER_TLS_KEY="+ledgerTLS.Key,
		// What Core calls, and nothing else.
		"LEDGER_ALLOW=core=CreateCalendar,CreateAsset,SetAssetStatus,CreateEntity,OpenAccount,SetAccountConstraints,CloseAccount,PostTransaction,GetBalances,ListPostings,CloseDay,ListHolds,GetCommand,DefineMetadataField,CreateHold,CaptureHold,ReleaseHold",
		"CORE_LEDGER_URL=https://"+ledgerAddr,
		"CORE_LEDGER_TLS_CA="+coreTLS.CA, "CORE_LEDGER_TLS_CERT="+coreTLS.Cert, "CORE_LEDGER_TLS_KEY="+coreTLS.Key,
		"CORE_SERVICE_ADDR="+s.ServiceAddr,
		"CORE_SERVICE_TLS_CA="+coreTLS.CA, "CORE_SERVICE_TLS_CERT="+coreTLS.Cert, "CORE_SERVICE_TLS_KEY="+coreTLS.Key,
		// Hooks serves it; until then a type code with a hook fails by its policy.
		"CORE_HOOK_URL=https://"+HooksAddr,
		"CORE_HOOK_TLS_CA="+coreTLS.CA, "CORE_HOOK_TLS_CERT="+coreTLS.Cert, "CORE_HOOK_TLS_KEY="+coreTLS.Key,
		"CORE_SERVICE_ALLOW="+ServiceAllow, "CORE_SERVICE_TYPE_CODES="+ServiceTypeCodes,
		"GATEWAY_WRAPPING_KEY_FILE="+filepath.Join(dir, "wrapping.key"), // written by Webhooks
		"GATEWAY_CORE_URL=https://"+s.ServiceAddr,
		"GATEWAY_CORE_TLS_CA="+gatewayTLS.CA, "GATEWAY_CORE_TLS_CERT="+gatewayTLS.Cert, "GATEWAY_CORE_TLS_KEY="+gatewayTLS.Key,
		"CORE_OIDC_ISSUER="+Issuer, "CORE_OIDC_AUDIENCE="+ClientID, "CONSOLE_OIDC_CLIENT_SECRET="+ClientSecret)

	Step("build the ledger and core binaries")
	ledger, err := s.Build("./ledger/cmd/ledger")
	if err != nil {
		return nil, err
	}
	core, err := s.Build("./core/cmd/core")
	if err != nil {
		return nil, err
	}
	s.ledger = ledger
	Step("ledger maintain, core maintain (migrations, as the owner roles)")
	if err := s.command(ledger, "maintain").Run(); err != nil {
		return nil, fmt.Errorf("ledger maintain (is the Postgres from `make up` running?): %w", err)
	}
	if err := s.command(core, "maintain").Run(); err != nil {
		return nil, fmt.Errorf("core maintain (a Postgres volume from before Core existed lacks its roles: `make down && make up`): %w", err)
	}
	Step("ledger admin create-tenant")
	out, err := s.command(ledger, "admin", "create-tenant").Output()
	if err != nil {
		return nil, err
	}
	s.TenantID = strings.TrimSpace(string(out))
	fmt.Println("   tenant", s.TenantID)

	Step("ledger serve on " + ledgerAddr + ", for callers with a certificate of the dev CA")
	s.startLedger = func() (func(), error) {
		return s.serve(ledgerAddr, ledger, "serve", "-addr", ledgerAddr, "-root-key-file", keyFile, "-root-dir", filepath.Join(dir, "roots"))
	}
	if err := s.StartLedger(); err != nil {
		return nil, err
	}
	Step("core admin bootstrap-tenant (calendar, EUR, entity, internal accounts, product with a monthly fee of 5.00, posting rules)")
	if err := s.command(core, "admin", "bootstrap-tenant", "-monthly-fee", "500", s.TenantID).Run(); err != nil {
		return nil, err
	}
	Step("core admin set-staff-role: the tenant's staff, by the subject of their Dex tokens")
	for email, role := range staff {
		_, subject, err := Token(email)
		if err != nil {
			return nil, err
		}
		if err := s.command(core, "admin", "set-staff-role", s.TenantID, subject, role).Run(); err != nil {
			return nil, err
		}
	}
	Step("core serve on " + s.CoreAddr)
	if err := s.Serve(s.CoreAddr, core, "serve", "-addr", s.CoreAddr); err != nil {
		return nil, err
	}
	return s, nil
}
