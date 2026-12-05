// Package edge is the public API of the Gateway: cbs.gateway.v1. A tenant's
// own systems call it with a credential of their own; what they reach is
// their tenant's and nothing else.
//
// The caller is a machine with a token of the identity provider, from the
// client-credentials grant. The token names the credential; its tenant and
// scopes are the Gateway's own data (credentials), found by the token's
// subject.
//
// It serves the webhook operations, and the documentation site for
// integrators under /docs/, which needs no credential (devdocs). Core's
// commands and queries, which the book also puts at this edge, are not here
// yet.
package edge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	gatewayv1 "github.com/raphi011/cbs/api/gen/cbs/gateway/v1"
	"github.com/raphi011/cbs/api/gen/cbs/gateway/v1/gatewayv1connect"
	"github.com/raphi011/cbs/gateway/internal/devdocs"
	"github.com/raphi011/cbs/gateway/internal/edge/store"
	"github.com/raphi011/cbs/gateway/internal/webhooks"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/signing"
	"github.com/raphi011/cbs/platform/telemetry"
)

// The scopes of a credential. None includes another.
const (
	ScopeRead  = "webhooks:read"  // see the endpoints and the parked streams
	ScopeWrite = "webhooks:write" // add and disable endpoints, replay
	// ScopeRestricted is needed on top of ScopeWrite to add an endpoint that
	// gets personal fields.
	ScopeRestricted = "webhooks:restricted"
)

// Scopes are all the scopes there are.
var Scopes = []string{ScopeRead, ScopeWrite, ScopeRestricted}

// needs is the scope each operation of WebhookService needs. An operation
// that is not listed is refused to everyone.
var needs = map[string]string{
	"AddEndpoint":     ScopeWrite,
	"ListEndpoints":   ScopeRead,
	"DisableEndpoint": ScopeWrite,
	"ListParked":      ScopeRead,
	"Replay":          ScopeWrite,
}

// Credential is the caller of a request.
type Credential struct {
	Subject  string // of the identity provider's token
	TenantID id.ID
	Scopes   []string
}

type key struct{}

func with(ctx context.Context, c Credential) context.Context {
	return context.WithValue(ctx, key{}, c)
}

// from returns the caller. Every request the API handles has one.
func from(ctx context.Context) Credential {
	c, _ := ctx.Value(key{}).(Credential)
	return c
}

// Authenticator turns a request's bearer token into the caller.
type Authenticator struct {
	verifier *oidc.IDTokenVerifier
	db       store.DBTX
}

// NewAuthenticator reads the issuer's discovery document and keys. A token
// is accepted if the issuer signed it and it has not expired. Its audience
// is not checked: a client-credentials token is made out to the client
// itself, and what the client may do is the row of its subject.
func NewAuthenticator(ctx context.Context, issuer string, db store.DBTX) (*Authenticator, error) {
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("edge: identity provider: %w", err)
	}
	return &Authenticator{verifier: provider.Verifier(&oidc.Config{SkipClientIDCheck: true}), db: db}, nil
}

// Authenticate returns the caller of r, or a Connect error: unauthenticated
// without an accepted token, permission_denied for a subject that has no
// credential or a revoked one.
func (a *Authenticator) Authenticate(r *http.Request) (Credential, error) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return Credential{}, connect.NewError(connect.CodeUnauthenticated, errors.New("no bearer token"))
	}
	token, err := a.verifier.Verify(r.Context(), raw)
	if err != nil {
		// The reason stays here: it tells a guesser what to change.
		slog.InfoContext(r.Context(), "edge: token refused", "error", err)
		return Credential{}, connect.NewError(connect.CodeUnauthenticated, errors.New("the token is not accepted"))
	}
	row, err := store.New(a.db).Get(r.Context(), token.Subject)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.RevokedAt.Valid) {
		// One answer for both: it does not say which subjects once had one.
		return Credential{}, connect.NewError(connect.CodePermissionDenied, errors.New("no credential at the Gateway"))
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "edge: credential lookup failed", "error", err)
		return Credential{}, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return Credential{Subject: token.Subject, TenantID: row.TenantID, Scopes: row.Scopes}, nil
}

// Stored is a credential as the Gateway keeps it.
type Stored struct {
	Credential
	CreatedAt time.Time
	RevokedAt *time.Time
}

// AddCredential gives a subject of the identity provider its tenant and
// scopes. A subject has one credential for good, also after it is revoked.
// It needs the owner role.
func AddCredential(ctx context.Context, db store.DBTX, subject string, tenantID id.ID, scopes []string) error {
	if subject == "" || tenantID.IsZero() {
		return errors.New("edge: subject and tenant must be set")
	}
	for i, s := range scopes {
		if !slices.Contains(Scopes, s) || slices.Contains(scopes[:i], s) {
			return fmt.Errorf("edge: scope %q is unknown or given twice; the scopes are %s", s, strings.Join(Scopes, ", "))
		}
	}
	if scopes == nil {
		scopes = []string{}
	}
	return store.New(db).Insert(ctx, store.InsertParams{Subject: subject, TenantID: tenantID, Scopes: scopes})
}

// Credentials lists a tenant's credentials, the revoked ones too.
func Credentials(ctx context.Context, db store.DBTX, tenantID id.ID) ([]Stored, error) {
	rows, err := store.New(db).List(ctx, tenantID)
	out := make([]Stored, 0, len(rows))
	for _, r := range rows {
		s := Stored{Subject: r.Subject, TenantID: r.TenantID, Scopes: r.Scopes, CreatedAt: r.CreatedAt.Time}
		if r.RevokedAt.Valid {
			s.RevokedAt = &r.RevokedAt.Time
		}
		out = append(out, s)
	}
	return out, err
}

// ErrNoCredential says that the subject has no credential that is not
// revoked.
var ErrNoCredential = errors.New("edge: no such credential, or it is revoked already")

// Revoke ends a credential for good, from the next request on. It needs the
// owner role.
func Revoke(ctx context.Context, db store.DBTX, subject string) error {
	n, err := store.New(db).Revoke(ctx, subject)
	if err == nil && n == 0 {
		return ErrNoCredential
	}
	return err
}

// Service serves cbs.gateway.v1.WebhookService on the caller's tenant.
type Service struct {
	queue        *webhooks.Queue
	clock        clock.Clock
	allowPrivate bool
}

// New returns the service. allowPrivate lifts the rule that an endpoint is
// https at a public address, for dev and tests.
func New(queue *webhooks.Queue, c clock.Clock, allowPrivate bool) *Service {
	return &Service{queue: queue, clock: c, allowPrivate: allowPrivate}
}

// Handler returns the path and the HTTP handler of the WebhookService.
// authenticate names the caller of a request, or returns the Connect error
// to answer with. The caller's scopes must allow the operation; the tenant
// of the request is the caller's.
func (s *Service) Handler(authenticate func(*http.Request) (Credential, error), opts ...connect.HandlerOption) (string, http.Handler) {
	prefix, h := gatewayv1connect.NewWebhookServiceHandler(s, opts...)
	errs := connect.NewErrorWriter()
	return prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		operation := path.Base(r.URL.Path)
		caller, err := authenticate(r)
		if scope, known := needs[operation]; err == nil && (!known || !slices.Contains(caller.Scopes, scope)) {
			err = connect.NewError(connect.CodePermissionDenied, errors.New("the credential lacks the scope of this operation"))
		}
		if err != nil {
			_ = errs.Write(w, r, err)
			return
		}
		// Who did what: the one record of it there is.
		slog.InfoContext(r.Context(), "edge: call", "operation", operation, "subject", caller.Subject, "tenant_id", caller.TenantID)
		h.ServeHTTP(w, r.WithContext(with(r.Context(), caller)))
	})
}

func (s *Service) AddEndpoint(ctx context.Context, req *connect.Request[gatewayv1.AddEndpointRequest]) (*connect.Response[gatewayv1.AddEndpointResponse], error) {
	caller := from(ctx)
	if req.Msg.Restricted && !slices.Contains(caller.Scopes, ScopeRestricted) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("the credential lacks the scope for a restricted endpoint"))
	}
	e, err := s.queue.AddEndpoint(ctx, s.clock, caller.TenantID, req.Msg.Url, req.Msg.Restricted, s.allowPrivate)
	if err != nil {
		return nil, answer(ctx, err)
	}
	return connect.NewResponse(&gatewayv1.AddEndpointResponse{EndpointId: e.ID.String(), KeyId: e.KeyID, PublicKey: e.PublicKey}), nil
}

func (s *Service) ListEndpoints(ctx context.Context, _ *connect.Request[gatewayv1.ListEndpointsRequest]) (*connect.Response[gatewayv1.ListEndpointsResponse], error) {
	endpoints, err := s.queue.Endpoints(ctx, from(ctx).TenantID)
	if err != nil {
		return nil, answer(ctx, err)
	}
	resp := &gatewayv1.ListEndpointsResponse{}
	for _, e := range endpoints {
		resp.Endpoints = append(resp.Endpoints, &gatewayv1.Endpoint{
			EndpointId: e.ID.String(), Url: e.URL, Restricted: e.Restricted, Disabled: e.Disabled, KeyId: e.KeyID, PublicKey: e.PublicKey,
		})
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) DisableEndpoint(ctx context.Context, req *connect.Request[gatewayv1.DisableEndpointRequest]) (*connect.Response[gatewayv1.DisableEndpointResponse], error) {
	endpointID, err := parseID("endpoint_id", req.Msg.EndpointId)
	if err != nil {
		return nil, err
	}
	if err := s.queue.DisableEndpoint(ctx, from(ctx).TenantID, endpointID); err != nil {
		return nil, answer(ctx, err)
	}
	return connect.NewResponse(&gatewayv1.DisableEndpointResponse{}), nil
}

func (s *Service) ListParked(ctx context.Context, _ *connect.Request[gatewayv1.ListParkedRequest]) (*connect.Response[gatewayv1.ListParkedResponse], error) {
	parked, err := s.queue.Parked(ctx, from(ctx).TenantID)
	if err != nil {
		return nil, answer(ctx, err)
	}
	resp := &gatewayv1.ListParkedResponse{}
	for _, p := range parked {
		resp.Parked = append(resp.Parked, &gatewayv1.ParkedStream{
			EndpointId: p.EndpointID.String(), StreamKey: p.StreamKey, EventId: p.EventID.String(), EventType: p.EventType,
			Attempts: int32(p.Attempts), LastError: p.LastError, ReceivedAt: timestamppb.New(p.ReceivedAt), Waiting: p.Waiting,
		})
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) Replay(ctx context.Context, req *connect.Request[gatewayv1.ReplayRequest]) (*connect.Response[gatewayv1.ReplayResponse], error) {
	endpointID, err := parseID("endpoint_id", req.Msg.EndpointId)
	if err != nil {
		return nil, err
	}
	if err := s.queue.Replay(ctx, s.clock, from(ctx).TenantID, endpointID, req.Msg.StreamKey); err != nil {
		return nil, answer(ctx, err)
	}
	return connect.NewResponse(&gatewayv1.ReplayResponse{}), nil
}

func parseID(field, s string) (id.ID, error) {
	v, err := id.Parse(s)
	if err != nil || v.IsZero() {
		return id.ID{}, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s: not an id", field))
	}
	return v, nil
}

// answer is the Connect error for a failure of the queue. One that is not
// the caller's is logged and answered without its text.
func answer(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, webhooks.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("not found"))
	case errors.Is(err, webhooks.ErrURL), errors.Is(err, webhooks.ErrTarget):
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	slog.ErrorContext(ctx, "edge: request failed", "error", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

// maxRequest bounds a request's message: the largest is a URL.
const maxRequest = 64 << 10

// Config is what Run needs besides the database.
type Config struct {
	Addr         string // listen address; loopback only, as the listener has no TLS
	Issuer       string // of the identity provider
	Clock        clock.Clock
	AllowPrivate bool            // endpoints may be http and at private addresses: dev only
	Wrapper      signing.Wrapper // of the signing keys of the endpoints it adds
}

// Run serves the edge until ctx ends.
func Run(ctx context.Context, pool *pgxpool.Pool, cfg Config) error {
	// The listener has no TLS, and a token that is read off the wire can be
	// used by whoever read it.
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return fmt.Errorf("edge: listen address: %w", err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("edge: listen address %q is not a loopback address", cfg.Addr)
	}
	queue, err := webhooks.Open(pool, cfg.Wrapper)
	if err != nil {
		return err
	}
	authenticator, err := NewAuthenticator(ctx, cfg.Issuer, pool)
	if err != nil {
		return err
	}
	docs, err := devdocs.New()
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle(devdocs.Prefix, docs) // outside the authenticator: the site is public
	mux.Handle(New(queue, cfg.Clock, cfg.AllowPrivate).Handler(authenticator.Authenticate,
		connect.WithInterceptors(telemetry.Interceptor()), connect.WithReadMaxBytes(maxRequest)))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true) // gRPC without TLS
	server := &http.Server{Handler: mux, Protocols: protocols, ReadHeaderTimeout: 10 * time.Second}
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "edge: serving", "addr", listener.Addr().String(), "issuer", cfg.Issuer, "allow_private_endpoints", cfg.AllowPrivate)
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	// The requests under way get to finish.
	grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return server.Shutdown(grace)
}
