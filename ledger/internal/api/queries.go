package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/ledger/internal/chain"
	"github.com/raphi011/cbs/ledger/internal/posting"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/id"
)

const (
	defaultPageSize = 100
	maxPageSize     = 1000
)

func notFound(what string) error {
	return connect.NewError(connect.CodeNotFound, errors.New(what+" not found"))
}

func (s *service) GetBalances(ctx context.Context, req *connect.Request[ledgerv1.GetBalancesRequest]) (*connect.Response[ledgerv1.GetBalancesResponse], error) {
	if len(req.Msg.GetAccountIds()) > maxPageSize {
		return nil, invalid("account_ids: at most %d", maxPageSize)
	}
	accountIDs, err := parseIDs("account_ids", req.Msg.GetAccountIds())
	if err != nil {
		return nil, err
	}
	distinct := map[id.ID]bool{}
	for _, accountID := range accountIDs {
		distinct[accountID] = true
	}
	resp := &ledgerv1.GetBalancesResponse{}
	err = s.inTx(ctx, func(q *store.Queries, _ id.ID) error {
		balances, err := q.GetBalances(ctx, accountIDs)
		if err != nil {
			return err
		}
		if len(balances) != len(distinct) {
			return notFound("account")
		}
		resp.Balances = toBalances(balances)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) ListPostings(ctx context.Context, req *connect.Request[ledgerv1.ListPostingsRequest]) (*connect.Response[ledgerv1.ListPostingsResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	if m.GetBeforeSeq() < 0 || m.GetPageSize() < 0 || m.GetPageSize() > maxPageSize {
		return nil, invalid("before_seq and page_size: not negative, page_size at most %d", maxPageSize)
	}
	beforeSeq, pageSize := m.GetBeforeSeq(), m.GetPageSize()
	if beforeSeq == 0 {
		beforeSeq = math.MaxInt64
	}
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	resp := &ledgerv1.ListPostingsResponse{}
	err = s.inTx(ctx, func(q *store.Queries, _ id.ID) error {
		rows, err := q.ListPostings(ctx, store.ListPostingsParams{AccountID: accountID, BeforeSeq: beforeSeq, Limit: pageSize})
		if err != nil {
			return err
		}
		postings := make([]store.Posting, len(rows))
		resp.Transactions = map[string]*ledgerv1.TransactionHeader{}
		for i, r := range rows {
			postings[i] = r.Posting
			metadata, err := metadataValues(r.Metadata)
			if err != nil {
				return err
			}
			resp.Transactions[r.Posting.TransactionID.String()] = &ledgerv1.TransactionHeader{
				TypeCode: r.TypeCode, ReversesTransactionId: idString(r.ReversesTransactionID), HoldId: idString(r.HoldID), Metadata: metadata,
			}
		}
		resp.Postings = toPostings(postings)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) GetTransaction(ctx context.Context, req *connect.Request[ledgerv1.GetTransactionRequest]) (*connect.Response[ledgerv1.GetTransactionResponse], error) {
	transactionID, err := parseID("transaction_id", req.Msg.GetTransactionId())
	if err != nil {
		return nil, err
	}
	// The id carries the millisecond of booked_at, which selects the partition.
	bookedFrom := pgtype.Timestamptz{Time: transactionID.Time(), Valid: true}
	resp := &ledgerv1.GetTransactionResponse{}
	err = s.inTx(ctx, func(q *store.Queries, _ id.ID) error {
		t, err := q.GetTransaction(ctx, store.GetTransactionParams{TransactionID: transactionID, BookedFrom: bookedFrom})
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("transaction")
		}
		if err != nil {
			return err
		}
		postings, err := q.ListTransactionPostings(ctx, store.ListTransactionPostingsParams{TransactionID: transactionID, BookedFrom: bookedFrom})
		if err != nil {
			return err
		}
		metadata, err := metadataValues(t.Metadata)
		if err != nil {
			return err
		}
		resp = &ledgerv1.GetTransactionResponse{
			TransactionId:         t.TransactionID.String(),
			IdempotencyKey:        t.IdempotencyKey,
			TypeCode:              t.TypeCode,
			BookedAt:              timestamppb.New(t.BookedAt.Time),
			Metadata:              metadata,
			Actor:                 t.Actor,
			CorrelationId:         deref(t.CorrelationID),
			CausationId:           deref(t.CausationID),
			HashVersion:           int32(t.HashVersion),
			MetadataHash:          t.MetadataHash,
			HeaderHash:            t.HeaderHash,
			Postings:              toPostings(postings),
			ReversesTransactionId: idString(t.ReversesTransactionID),
			HoldId:                idString(t.HoldID),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) GetCommand(ctx context.Context, req *connect.Request[ledgerv1.GetCommandRequest]) (*connect.Response[ledgerv1.GetCommandResponse], error) {
	key := req.Msg.GetIdempotencyKey()
	if key == "" {
		return nil, invalid("idempotency_key: must be set")
	}
	resp := &ledgerv1.GetCommandResponse{}
	err := s.inTx(ctx, func(q *store.Queries, _ id.ID) error {
		c, err := q.GetLastCommand(ctx, key) // the log, not the key store: an answer however old
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("command")
		}
		if err != nil {
			return err
		}
		resp = &ledgerv1.GetCommandResponse{
			CommandType:     c.CommandType,
			Outcome:         ledgerv1.CommandOutcome(ledgerv1.CommandOutcome_value["COMMAND_OUTCOME_"+strings.ToUpper(c.Outcome)]),
			RejectionReason: deref(c.RejectionReason),
			Response:        c.Response,
			Actor:           c.Actor,
			ReceivedAt:      timestamppb.New(c.ReceivedAt.Time),
		}
		if c.TransactionID != nil {
			resp.TransactionId = c.TransactionID.String()
		}
		if c.HoldID != nil {
			resp.HoldId = c.HoldID.String()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) ListHolds(ctx context.Context, req *connect.Request[ledgerv1.ListHoldsRequest]) (*connect.Response[ledgerv1.ListHoldsResponse], error) {
	accountID, err := parseID("account_id", req.Msg.GetAccountId())
	if err != nil {
		return nil, err
	}
	resp := &ledgerv1.ListHoldsResponse{}
	// open_holds is small per account, so the list has no pages.
	err = s.inTx(ctx, func(q *store.Queries, _ id.ID) error {
		holds, err := q.ListOpenHolds(ctx, accountID)
		for _, h := range holds {
			resp.Holds = append(resp.Holds, toHold(h, true))
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) VerifyChain(ctx context.Context, req *connect.Request[ledgerv1.VerifyChainRequest]) (*connect.Response[ledgerv1.VerifyChainResponse], error) {
	accountID, err := parseID("account_id", req.Msg.GetAccountId())
	if err != nil {
		return nil, err
	}
	resp := &ledgerv1.VerifyChainResponse{}
	err = s.inTx(ctx, func(q *store.Queries, _ id.ID) error {
		// The head is read first; postings booked after it are beyond its seq.
		balances, err := q.GetBalances(ctx, []id.ID{accountID})
		if err != nil {
			return err
		}
		if len(balances) == 0 {
			return notFound("account")
		}
		head := balances[0]
		sum, err := chain.VerifyAccount(ctx, q, accountID, head.LastSeq, head.LastHash)
		if err == nil && !sum.Equal(head.Booked) {
			err = fmt.Errorf("%w: account %s: booked %s, postings sum to %s", chain.ErrBroken, accountID, head.Booked, sum)
		}
		if errors.Is(err, chain.ErrBroken) {
			resp.Failure = err.Error()
			return nil
		}
		resp.Valid, resp.Postings = err == nil, head.LastSeq
		return err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// metadataValues returns the values of a transaction's stored metadata, the
// fields that are not personal data.
func metadataValues(stored []byte) (map[string]string, error) {
	var fields map[string]posting.StoredField
	if err := json.Unmarshal(stored, &fields); err != nil {
		return nil, err
	}
	values := make(map[string]string, len(fields))
	for field, f := range fields {
		values[field] = f.Value
	}
	return values, nil
}

// idString is the text of an optional id, empty if there is none.
func idString(i *id.ID) string {
	if i == nil {
		return ""
	}
	return i.String()
}
