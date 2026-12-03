// Package tenant carries the tenant of a request: in the context, to the
// tenant's database pool, and into row-level security.
package tenant

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/raphi011/cbs/platform/id"
)

type ctxKey struct{}

// With returns a context that carries the tenant.
func With(ctx context.Context, tenantID id.ID) context.Context {
	return context.WithValue(ctx, ctxKey{}, tenantID)
}

// From returns the tenant in the context.
func From(ctx context.Context) (id.ID, bool) {
	tenantID, ok := ctx.Value(ctxKey{}).(id.ID)
	return tenantID, ok && !tenantID.IsZero()
}

// ErrNoTenant is returned when a context that must carry a tenant does not.
var ErrNoTenant = errors.New("tenant: no tenant in context")

// Resolver finds the tenant of a request from the caller's credential,
// never from the payload.
type Resolver interface {
	Resolve(r *http.Request) (id.ID, error)
}

// Header is the header HeaderResolver reads.
const Header = "Cbs-Tenant"

// HeaderResolver trusts the Cbs-Tenant header. It is safe only where every
// caller is trusted: the step 1 Ledger listening on localhost.
type HeaderResolver struct{}

func (HeaderResolver) Resolve(r *http.Request) (id.ID, error) {
	values := r.Header.Values(Header)
	if len(values) != 1 {
		return id.ID{}, fmt.Errorf("tenant: want exactly one %s header, got %d", Header, len(values))
	}
	tenantID, err := id.Parse(values[0])
	if err != nil || tenantID.IsZero() {
		return id.ID{}, fmt.Errorf("tenant: %s header is not a tenant id", Header)
	}
	return tenantID, nil
}

// Router is the routing table from tenant to database pool. A tenant without
// an entry of its own uses Default, so moving a tenant to a dedicated
// database is a configuration change.
type Router struct {
	Default   *pgxpool.Pool
	Dedicated map[id.ID]*pgxpool.Pool
}

// Pool returns the pool of the tenant's database.
func (r *Router) Pool(tenantID id.ID) *pgxpool.Pool {
	if p, ok := r.Dedicated[tenantID]; ok {
		return p
	}
	return r.Default
}

// Pools returns every database once, for jobs that span tenants.
func (r *Router) Pools() []*pgxpool.Pool {
	pools := []*pgxpool.Pool{r.Default}
	for _, p := range r.Dedicated {
		if !slices.Contains(pools, p) {
			pools = append(pools, p)
		}
	}
	return pools
}

// InTx runs fn in one READ COMMITTED transaction on the database of the
// context's tenant, with the row-level security variable set to that tenant.
// It commits when fn returns nil and rolls back otherwise.
func (r *Router) InTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tenantID, ok := From(ctx)
	if !ok {
		return ErrNoTenant
	}
	// Stated, not inherited: the locking rules assume READ COMMITTED whatever
	// default_transaction_isolation the database or role carries.
	return pgx.BeginTxFunc(ctx, r.Pool(tenantID), pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		// is_local = true: the value ends with the transaction and cannot
		// leak to the next user of a pooled connection.
		if _, err := tx.Exec(ctx, "SELECT set_config('cbs.tenant_id', $1, true)", tenantID.String()); err != nil {
			return fmt.Errorf("tenant: set row-level security variable: %w", err)
		}
		return fn(tx)
	})
}
