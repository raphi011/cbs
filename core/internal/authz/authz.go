// Package authz says who the caller of a request is and what they may do.
// The caller is a member of staff with a token of the identity provider;
// their tenant, role and legal entities are Core's own data (staff_roles,
// staff_entities), found by the token's subject.
package authz

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"

	"github.com/raphi011/cbs/core/internal/authz/store"
	"github.com/raphi011/cbs/platform/id"
)

type Role string

const (
	Maker   Role = "maker"   // enters commands
	Checker Role = "checker" // decides on the ones that need approval
)

// may lists, per operation of CoreService, the roles that may call it. An
// operation that is not listed is refused to everyone. A maker enters every
// command; a checker decides on approvals and enters nothing. The hold
// commands, PostInternalTransaction and OpenSuspenseItem are a rail's: no
// member of staff may call them.
var may = map[string][]Role{
	"OpenAccount":           {Maker},
	"PostTransaction":       {Maker},
	"SetPartyStatus":        {Maker},
	"BlockAccount":          {Maker},
	"UnblockAccount":        {Maker},
	"FreezeAccount":         {Maker},
	"UnfreezeAccount":       {Maker},
	"SetOverdraftLimit":     {Maker},
	"PostManualAdjustment":  {Maker},
	"SetPartyRole":          {Maker},
	"SetSigningRule":        {Maker},
	"CloseAccount":          {Maker},
	"CompleteClosure":       {Maker},
	"ResolveIntent":         {Maker},
	"RetryJob":              {Maker},
	"SetCalendarDay":        {Maker},
	"ChargeFee":             {Maker},
	"AssignIdentifier":      {Maker},
	"RetireIdentifier":      {Maker},
	"MoveIdentifier":        {Maker},
	"AddAsset":              {Maker},
	"SetAssetStatus":        {Maker},
	"CreateEntity":          {Maker},
	"CopyProduct":           {Maker},
	"ClearSuspenseItem":     {Maker},
	"SetHookPolicy":         {Maker},
	"Approve":               {Checker},
	"Reject":                {Checker},
	"GetAccount":            {Maker, Checker},
	"ListAccounts":          {Maker, Checker},
	"GetBalance":            {Maker, Checker},
	"ListTransactions":      {Maker, Checker},
	"ListApprovals":         {Maker, Checker},
	"ListStuckIntents":      {Maker, Checker},
	"ListFailedJobs":        {Maker, Checker},
	"ListCalendars":         {Maker, Checker},
	"ResolveIdentifier":     {Maker, Checker},
	"ListIdentifierHistory": {Maker, Checker},
	"ListEntities":          {Maker, Checker},
	"ListAssets":            {Maker, Checker},
	"ListSuspenseItems":     {Maker, Checker},
	"ListHookPolicies":      {Maker, Checker},
	"ListHookDecisions":     {Maker, Checker},
}

// Allowed reports whether the role may call the operation.
func Allowed(role Role, operation string) bool { return slices.Contains(may[operation], role) }

// Staff is the caller of a request.
type Staff struct {
	Subject  string // of the identity provider's token; the actor of what they do
	TenantID id.ID
	Role     Role
	// TypeCodes are the prefixes of the type codes a service may book. Nil
	// for staff: their commands say what they book.
	TypeCodes []string
	Service   bool // one of the platform's services, by its certificate
	// Entities are the legal entities the caller works for (ch. 9).
	// AllEntities: every one of the tenant, also one created later. A
	// service and the scheduler have all.
	Entities    []id.ID
	AllEntities bool
}

// Has reports whether the caller works for each of the entities. Without
// any, the question is about the whole tenant, which needs all of them.
func (s Staff) Has(entities ...id.ID) bool {
	if s.AllEntities {
		return true
	}
	return len(entities) > 0 && !slices.ContainsFunc(entities, func(e id.ID) bool { return !slices.Contains(s.Entities, e) })
}

// MayBook reports whether the caller may book the type code.
func (s Staff) MayBook(typeCode string) bool {
	return !s.Service || slices.ContainsFunc(s.TypeCodes, func(prefix string) bool { return strings.HasPrefix(typeCode, prefix) })
}

type key struct{}

func With(ctx context.Context, s Staff) context.Context { return context.WithValue(ctx, key{}, s) }

// From returns the caller. Every request the API handles has one.
func From(ctx context.Context) Staff {
	s, _ := ctx.Value(key{}).(Staff)
	return s
}

// Authenticator turns a request's bearer token into the caller.
type Authenticator struct {
	verifier *oidc.IDTokenVerifier
	db       store.DBTX
}

// New reads the issuer's discovery document and keys. A token is accepted
// if the issuer signed it for the audience and it has not expired.
func New(ctx context.Context, issuer, audience string, db store.DBTX) (*Authenticator, error) {
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("authz: identity provider: %w", err)
	}
	return &Authenticator{verifier: provider.Verifier(&oidc.Config{ClientID: audience}), db: db}, nil
}

// Authenticate returns the caller of r, or a Connect error: unauthenticated
// without an accepted token, permission_denied for someone without a role.
func (a *Authenticator) Authenticate(r *http.Request) (Staff, error) {
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return Staff{}, connect.NewError(connect.CodeUnauthenticated, errors.New("no bearer token"))
	}
	token, err := a.verifier.Verify(r.Context(), raw)
	if err != nil {
		// The reason stays here: it tells a guesser what to change.
		slog.InfoContext(r.Context(), "core: token refused", "error", err)
		return Staff{}, connect.NewError(connect.CodeUnauthenticated, errors.New("the token is not accepted"))
	}
	row, err := store.New(a.db).Get(r.Context(), token.Subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return Staff{}, connect.NewError(connect.CodePermissionDenied, errors.New("no role in Core"))
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "core: staff lookup failed", "error", err)
		return Staff{}, connect.NewError(connect.CodeInternal, errors.New("internal error"))
	}
	return Staff{
		Subject: token.Subject, TenantID: row.TenantID, Role: Role(row.Role), Entities: row.Entities, AllEntities: row.AllEntities,
	}, nil
}

// SetRole gives a subject its tenant, its role and its entities, replacing
// what it had: every entity if all, the given ones otherwise. It needs the
// owner role, and a transaction: it is two statements.
func SetRole(ctx context.Context, tx pgx.Tx, subject string, tenantID id.ID, role Role, all bool, entities []id.ID) error {
	if subject == "" || (role != Maker && role != Checker) {
		return fmt.Errorf("authz: subject must be set and role must be %s or %s", Maker, Checker)
	}
	if all == (len(entities) > 0) {
		return errors.New("authz: either every entity or at least one")
	}
	q := store.New(tx)
	if err := q.Set(ctx, store.SetParams{Subject: subject, TenantID: tenantID, Role: string(role), AllEntities: all}); err != nil {
		return err
	}
	return q.SetEntities(ctx, store.SetEntitiesParams{Subject: subject, Entities: entities})
}
