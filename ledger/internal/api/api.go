// Package api serves cbs.ledger.v1.LedgerService: request validation, the
// request hash, idempotency through the commands table, and the queries.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/api/gen/cbs/ledger/v1/ledgerv1connect"
	"github.com/raphi011/cbs/ledger/internal/accounts"
	"github.com/raphi011/cbs/ledger/internal/posting"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/fieldcrypt"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
	"github.com/raphi011/cbs/platform/tenant"
)

type service struct {
	router *tenant.Router
	clock  clock.Clock
	keys   fieldcrypt.KeyProvider // nil: personal metadata fields are refused
}

// NewHandler returns the path and the HTTP handler of the LedgerService.
// The tenant of every request comes from the resolver. keys encrypts
// personal metadata fields; without it they are refused. The options are
// those of the Connect handler, such as interceptors.
func NewHandler(router *tenant.Router, c clock.Clock, resolver tenant.Resolver, keys fieldcrypt.KeyProvider, opts ...connect.HandlerOption) (string, http.Handler) {
	path, h := ledgerv1connect.NewLedgerServiceHandler(&service{router: router, clock: c, keys: keys}, opts...)
	errs := connect.NewErrorWriter()
	return path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantID, err := resolver.Resolve(r)
		if err != nil {
			_ = errs.Write(w, r, connect.NewError(connect.CodeUnauthenticated, err))
			return
		}
		h.ServeHTTP(w, r.WithContext(tenant.With(r.Context(), tenantID)))
	})
}

// inTx runs fn in one transaction of the request's tenant and maps errors to
// Connect codes. An error it does not know is logged and answered without
// its text.
func (s *service) inTx(ctx context.Context, fn func(q *store.Queries, tenantID id.ID) error) error {
	tenantID, _ := tenant.From(ctx)
	err := s.router.InTx(ctx, func(tx pgx.Tx) error { return fn(store.New(tx), tenantID) })
	var connectErr *connect.Error
	var pgErr *pgconn.PgError
	switch {
	case err == nil || errors.As(err, &connectErr):
		return err
	case errors.Is(err, tenant.ErrNoTenant):
		return connect.NewError(connect.CodeUnauthenticated, err)
	case errors.Is(err, posting.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, posting.ErrPersonalMetadata):
		return connect.NewError(connect.CodeUnimplemented, err)
	case errors.As(err, &pgErr) && pgErr.Code == "22021": // character_not_in_repertoire
		return invalid("text must not contain the character U+0000")
	case errors.As(err, &pgErr) && pgErr.Code == "23505": // unique_violation
		return connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("already exists (%s)", pgErr.ConstraintName))
	case errors.As(err, &pgErr) && pgErr.Code == "23503": // foreign_key_violation
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("a referenced object does not exist (%s)", pgErr.ConstraintName))
	}
	// The text of a database error stays in the log.
	slog.ErrorContext(ctx, "ledger: request failed", "error", err)
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

func invalid(format string, args ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, args...))
}

func parseID(field, s string) (id.ID, error) {
	v, err := id.Parse(s)
	if err != nil || v.IsZero() {
		return id.ID{}, invalid("%s: not an id", field)
	}
	return v, nil
}

func parseIDs(field string, in []string) ([]id.ID, error) {
	out := make([]id.ID, len(in))
	for i, s := range in {
		var err error
		if out[i], err = parseID(field, s); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func parseAmount(field, s string) (money.Amount, error) {
	v, err := money.Parse(s)
	if err != nil {
		return money.Amount{}, invalid("%s: not an integer amount in canonical form", field)
	}
	return v, nil
}

func parseDate(field, s string) (time.Time, error) {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return time.Time{}, invalid("%s: not a date in the form YYYY-MM-DD", field)
	}
	return t, nil
}

// enumText maps an enum value such as ASSET_CLASS_FIAT to the text stored in
// the database, "fiat". The zero value and unknown numbers are invalid.
func enumText[E interface {
	~int32
	String() string
}](field, prefix string, e E) (string, error) {
	name, ok := strings.CutPrefix(e.String(), prefix)
	if e == 0 || !ok {
		return "", invalid("%s: not set or unknown", field)
	}
	return strings.ToLower(name), nil
}

func directionText(d ledgerv1.Direction) (string, bool) {
	switch d {
	case ledgerv1.Direction_DIRECTION_DEBIT:
		return posting.Debit, true
	case ledgerv1.Direction_DIRECTION_CREDIT:
		return posting.Credit, true
	}
	return "", false
}

func toBalance(b store.Balance) *ledgerv1.Balance {
	return &ledgerv1.Balance{
		AccountId:    b.AccountID.String(),
		Booked:       b.Booked.String(),
		PendingDebit: b.PendingDebit.String(),
		Reserved:     b.Reserved.String(),
		CreditLimit:  b.CreditLimit.String(),
		Available:    accounts.Available(b).String(),
		LastSeq:      b.LastSeq,
	}
}

func toBalances(in []store.Balance) []*ledgerv1.Balance {
	out := make([]*ledgerv1.Balance, len(in))
	for i, b := range in {
		out[i] = toBalance(b)
	}
	return out
}

func toPostings(in []store.Posting) []*ledgerv1.Posting {
	out := make([]*ledgerv1.Posting, len(in))
	for i, p := range in {
		direction := ledgerv1.Direction_DIRECTION_CREDIT
		if p.Direction == posting.Debit {
			direction = ledgerv1.Direction_DIRECTION_DEBIT
		}
		out[i] = &ledgerv1.Posting{
			AccountId:     p.AccountID.String(),
			Seq:           p.Seq,
			TransactionId: p.TransactionID.String(),
			EntityId:      p.EntityID.String(),
			AssetId:       p.AssetID.String(),
			Direction:     direction,
			Amount:        p.Amount.String(),
			BookedAt:      timestamppb.New(p.BookedAt.Time),
			BusinessDate:  p.BusinessDate.Time.Format(time.DateOnly),
			ValueDate:     p.ValueDate.Time.Format(time.DateOnly),
			BalanceAfter:  p.BalanceAfter.String(),
			HashVersion:   int32(p.HashVersion),
			Hash:          p.Hash,
		}
	}
	return out
}

// optional stores an empty string as NULL.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
