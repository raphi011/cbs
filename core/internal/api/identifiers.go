package api

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/core/internal/accounts"
	"github.com/raphi011/cbs/core/internal/assets"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/commandlog"
	"github.com/raphi011/cbs/core/internal/identifiers"
	"github.com/raphi011/cbs/core/internal/outbox"
	"github.com/raphi011/cbs/core/internal/readaudit"
	"github.com/raphi011/cbs/platform/id"
)

const maxIdentifierLen = 64

// change is a command as the history of an identifier records it.
func (s *Service) change(tenantID id.ID, from outbox.Origin) identifiers.Change {
	return identifiers.Change{TenantID: tenantID, Actor: from.Actor, Key: from.CausationID, At: s.clock.Now()}
}

func toIdentifier(i identifiers.Identifier) *corev1.Identifier {
	out := &corev1.Identifier{Type: i.Type, Value: i.Value, Status: i.Status}
	if i.AccountID != nil {
		out.AccountId = i.AccountID.String()
	}
	return out
}

// named checks the type and value that name an identifier.
func named(typ, value string) error {
	if typ != identifiers.TypeIBAN && typ != identifiers.TypeLegacy {
		return invalid("type: must be %s or %s", identifiers.TypeIBAN, identifiers.TypeLegacy)
	}
	if value == "" || len(value) > maxIdentifierLen {
		return invalid("value: must have 1 to %d bytes", maxIdentifierLen)
	}
	return nil
}

// reserve takes the next IBAN of the product's entity for an opening that
// waits for its checker, and puts it in the pending command.
func (s *Service) reserve(ctx context.Context, tx pgx.Tx, tenantID id.ID, cmd *corev1.PendingCommand, from outbox.Origin) (rejection string, err error) {
	product, rejection, err := productOf(ctx, tx, cmd.GetOpenAccount())
	if err != nil || rejection != "" {
		return rejection, err
	}
	cmd.ReservedIban, err = identifiers.Issue(ctx, tx, s.change(tenantID, from), product.EntityID, nil, identifiers.Reserved)
	if errors.Is(err, identifiers.ErrNoNumber) {
		return "number_range_unavailable", nil
	}
	return "", err
}

// release retires the IBAN of an opening that will not happen.
func (s *Service) release(ctx context.Context, tx pgx.Tx, tenantID id.ID, cmd *corev1.PendingCommand, from outbox.Origin) error {
	if cmd.GetReservedIban() == "" {
		return nil
	}
	return identifiers.Set(ctx, tx, s.change(tenantID, from), identifiers.TypeIBAN, cmd.GetReservedIban(), nil, identifiers.Retired)
}

// assigned writes the event of an identifier that names its account from
// now on, in the stream of an account: its own, or after a move also the
// one it named before.
func (s *Service) assigned(ctx context.Context, tx pgx.Tx, tenantID, stream id.ID, i identifiers.Identifier, previous *id.ID, from outbox.Origin) error {
	return s.emitAccount(ctx, tx, tenantID, stream, from, func(e *eventsv1.Event) {
		p := &eventsv1.AccountIdentifierAssigned{AccountId: i.AccountID.String(), IdentifierType: i.Type, Value: i.Value}
		if previous != nil {
			p.PreviousAccountId = previous.String()
		}
		e.Payload = &eventsv1.Event_AccountIdentifierAssigned{AccountIdentifierAssigned: p}
	})
}

func (s *Service) retired(ctx context.Context, tx pgx.Tx, tenantID id.ID, i identifiers.Identifier, from outbox.Origin) error {
	return s.emitAccount(ctx, tx, tenantID, *i.AccountID, from, func(e *eventsv1.Event) {
		e.Payload = &eventsv1.Event_AccountIdentifierRetired{AccountIdentifierRetired: &eventsv1.AccountIdentifierRetired{
			AccountId: i.AccountID.String(), IdentifierType: i.Type, Value: i.Value,
		}}
	})
}

func (s *Service) AssignIdentifier(ctx context.Context, req *connect.Request[corev1.AssignIdentifierRequest]) (*connect.Response[corev1.AssignIdentifierResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	switch {
	case m.GetType() == identifiers.TypeIBAN && m.GetValue() == "":
	case m.GetType() == identifiers.TypeLegacy && named(m.GetType(), m.GetValue()) == nil:
	default:
		return nil, invalid("type and value: %s without a value, or %s with one of 1 to %d bytes", identifiers.TypeIBAN, identifiers.TypeLegacy, maxIdentifierLen)
	}
	resp := &corev1.AssignIdentifierResponse{}
	hash := commandlog.Hash("AssignIdentifier", accountID.String(), m.GetType(), m.GetValue())
	err = s.run(ctx, req.Header(), m.GetMeta(), "AssignIdentifier", hash, resp,
		func(tx pgx.Tx, tenantID id.ID, _ *ledgerv1.CommandMeta) (prepared, error) {
			reject := func(reason string) (prepared, error) {
				resp.RejectionReason = reason
				return prepared{accountID: &accountID, rejection: reason}, nil
			}
			a, err := accounts.Lock(ctx, tx, accountID)
			switch {
			case errors.Is(err, accounts.ErrNotFound):
				return reject("account_not_found")
			case err != nil:
				return prepared{}, err
			case a.Status == accounts.StatusClosed:
				return reject("account_closed")
			}
			from := origin(ctx, req.Header(), m.GetMeta())
			i := identifiers.Identifier{Type: m.GetType(), Value: m.GetValue(), AccountID: &accountID, Status: identifiers.Active}
			if a.Status == accounts.StatusPending {
				i.Status = identifiers.Reserved
			}
			if i.Type == identifiers.TypeIBAN {
				i.Value, err = identifiers.Issue(ctx, tx, s.change(tenantID, from), a.EntityID, &accountID, i.Status)
			} else {
				err = identifiers.Add(ctx, tx, s.change(tenantID, from), i.Type, i.Value, &accountID, i.Status)
			}
			switch {
			case errors.Is(err, identifiers.ErrNoNumber):
				return reject("number_range_unavailable")
			case errors.Is(err, identifiers.ErrExists):
				return reject("identifier_exists")
			case err != nil:
				return prepared{}, err
			}
			resp.Identifier = toIdentifier(i)
			if i.Status == identifiers.Active {
				err = s.assigned(ctx, tx, tenantID, accountID, i, nil, from)
			}
			return prepared{accountID: &accountID}, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) RetireIdentifier(ctx context.Context, req *connect.Request[corev1.RetireIdentifierRequest]) (*connect.Response[corev1.RetireIdentifierResponse], error) {
	m := req.Msg
	if err := named(m.GetType(), m.GetValue()); err != nil {
		return nil, err
	}
	resp := &corev1.RetireIdentifierResponse{}
	err := s.run(ctx, req.Header(), m.GetMeta(), "RetireIdentifier", commandlog.Hash("RetireIdentifier", m.GetType(), m.GetValue()), resp,
		func(tx pgx.Tx, tenantID id.ID, _ *ledgerv1.CommandMeta) (prepared, error) {
			i, err := identifiers.Get(ctx, tx, m.GetType(), m.GetValue())
			switch {
			case errors.Is(err, identifiers.ErrNotFound):
				resp.RejectionReason = "identifier_not_found"
			case err != nil:
				return prepared{}, err
			case i.Status == identifiers.Reserved:
				// It names no account yet. Retired here, a pending account
				// could become active without the IBAN its opening answered with.
				resp.RejectionReason = "identifier_not_assigned"
			case i.AccountID != nil:
				// The account before the identifier, as every command locks them.
				if _, err := accounts.Lock(ctx, tx, *i.AccountID); err != nil {
					return prepared{}, err
				}
				locked, err := identifiers.Lock(ctx, tx, m.GetType(), m.GetValue())
				if err != nil {
					return prepared{}, err
				}
				if locked.AccountID == nil || *locked.AccountID != *i.AccountID {
					return prepared{}, connect.NewError(connect.CodeAborted, errors.New("the identifier was moved in the meantime; repeat the command"))
				}
				i = locked
			}
			if resp.RejectionReason != "" {
				return prepared{accountID: i.AccountID, rejection: resp.RejectionReason}, nil
			}
			if i.Status == identifiers.Active {
				from := origin(ctx, req.Header(), m.GetMeta())
				i.Status = identifiers.Retired
				if err := identifiers.Set(ctx, tx, s.change(tenantID, from), i.Type, i.Value, i.AccountID, i.Status); err != nil {
					return prepared{}, err
				}
				if err := s.retired(ctx, tx, tenantID, i, from); err != nil {
					return prepared{}, err
				}
			}
			resp.Identifier = toIdentifier(i)
			return prepared{accountID: i.AccountID}, nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) MoveIdentifier(ctx context.Context, req *connect.Request[corev1.MoveIdentifierRequest]) (*connect.Response[corev1.MoveIdentifierResponse], error) {
	m := req.Msg
	if err := named(m.GetType(), m.GetValue()); err != nil {
		return nil, err
	}
	accountID, err := parseID("to_account_id", m.GetToAccountId())
	if err != nil {
		return nil, err
	}
	resp := &corev1.MoveIdentifierResponse{}
	hash := commandlog.Hash("MoveIdentifier", m.GetType(), m.GetValue(), accountID.String())
	err = s.request(ctx, req, m.GetMeta(), hash, resp, &accountID,
		&corev1.PendingCommand{Command: &corev1.PendingCommand_MoveIdentifier{MoveIdentifier: m}},
		func(rejection, approvalID string) { resp.RejectionReason, resp.ApprovalId = rejection, approvalID })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// identifier reads an identifier for a query; an unknown one is not_found.
func identifier(ctx context.Context, tx pgx.Tx, typ, value string) (identifiers.Identifier, error) {
	i, err := identifiers.Get(ctx, tx, typ, value)
	if errors.Is(err, identifiers.ErrNotFound) {
		return i, connect.NewError(connect.CodeNotFound, errors.New("identifier not found"))
	}
	return i, err
}

// ResolveIdentifier is a read of the account the identifier names.
func (s *Service) ResolveIdentifier(ctx context.Context, req *connect.Request[corev1.ResolveIdentifierRequest]) (*connect.Response[corev1.ResolveIdentifierResponse], error) {
	m := req.Msg
	if err := named(m.GetType(), m.GetValue()); err != nil {
		return nil, err
	}
	out := &corev1.ResolveIdentifierResponse{}
	err := s.inTx(ctx, func(tx pgx.Tx, tenantID id.ID) error {
		i, err := identifier(ctx, tx, m.GetType(), m.GetValue())
		if err != nil {
			return err
		}
		out.Identifier = toIdentifier(i)
		if i.AccountID == nil {
			return nil
		}
		a, err := accounts.Get(ctx, tx, *i.AccountID)
		if errors.Is(err, accounts.ErrNotFound) {
			return nil // being opened
		} else if err != nil {
			return err
		}
		if err := entitled(ctx, a.EntityID); err != nil {
			return err
		}
		out.AccountStatus, out.AssetId, out.BlockCredits = a.Status, a.AssetID.String(), a.BlockCredits
		if out.AssetCode, err = assets.Code(ctx, tx, a.AssetID); err != nil {
			return err
		}
		codes, err := entityCodes(ctx, tx)
		if err != nil {
			return err
		}
		out.EntityCode = codes[a.EntityID]
		return readaudit.Record(ctx, tx, tenantID, id.New(s.clock), s.clock.Now(), authz.From(ctx).Subject, "ResolveIdentifier", a.AccountID)
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

// ListIdentifierHistory is a read of every account the identifier named.
func (s *Service) ListIdentifierHistory(ctx context.Context, req *connect.Request[corev1.ListIdentifierHistoryRequest]) (*connect.Response[corev1.ListIdentifierHistoryResponse], error) {
	m := req.Msg
	if err := named(m.GetType(), m.GetValue()); err != nil {
		return nil, err
	}
	out := &corev1.ListIdentifierHistoryResponse{}
	err := s.inTx(ctx, func(tx pgx.Tx, tenantID id.ID) error {
		if _, err := identifier(ctx, tx, m.GetType(), m.GetValue()); err != nil {
			return err
		}
		history, err := identifiers.History(ctx, tx, m.GetType(), m.GetValue())
		if err != nil {
			return err
		}
		shown := map[id.ID]bool{}
		for _, h := range history {
			change := &corev1.IdentifierChange{Seq: h.Seq, Status: h.Status, Actor: h.Actor, ChangedAt: timestamppb.New(h.ChangedAt.Time)}
			if h.AccountID != nil {
				change.AccountId = h.AccountID.String()
				if !shown[*h.AccountID] {
					shown[*h.AccountID] = true
					// The history names accounts: all of them the caller's.
					if err := commandEntitled(ctx, tx, "", h.AccountID); err != nil {
						return err
					}
					err := readaudit.Record(ctx, tx, tenantID, id.New(s.clock), s.clock.Now(), authz.From(ctx).Subject, "ListIdentifierHistory", *h.AccountID)
					if err != nil {
						return err
					}
				}
			}
			out.Changes = append(out.Changes, change)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}
