package api

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/ledger/internal/chain"
	"github.com/raphi011/cbs/ledger/internal/dayclose"
	"github.com/raphi011/cbs/ledger/internal/posting"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

const maxKeyLen = 255

// outcome is what a command leaves in its commands row besides the response.
type outcome struct {
	transactionID *id.ID
	holdID        *id.ID
	rejection     string // empty: accepted
	rejectedBy    *id.ID // the account a rejection is about
}

// requestHash starts the canonical encoding of a command's payload: the
// command type, then the payload fields in the order of the .proto file,
// length-prefixed as in the chain. A repeated field is its count followed by
// its elements; a map is its count followed by its entries sorted by key.
// Ids are hashed as their 16 bytes, everything else as the validated text.
// CommandMeta is not part of the payload.
func requestHash(commandType string) *chain.Encoder {
	return chain.NewEncoder(chain.TagRequest).Str(commandType)
}

// run executes a command exactly once per idempotency key within the
// idempotency window, in one database transaction: advisory lock on tenant
// and key, lookup of the key, fn, and the complete commands row with its
// key. fn fills resp. A replay of the same payload fills resp from the
// stored response without calling fn; the same key with another payload is
// an error. If fn fails, nothing is recorded.
//
// The issue time is checked before anything else. A command that passes was
// issued within the window, so it was first received no longer ago than the
// window plus the allowed skew, and its key is among those of window plus margin.
func (s *service) run(
	ctx context.Context, header http.Header, meta *ledgerv1.CommandMeta, commandType string, payload *chain.Encoder,
	resp proto.Message, fn func(q *store.Queries, tenantID id.ID) (outcome, error),
) error {
	key := meta.GetIdempotencyKey()
	if key == "" || len(key) > maxKeyLen {
		return invalid("meta.idempotency_key: must have 1 to %d bytes", maxKeyLen)
	}
	if meta.GetActor() == "" {
		return invalid("meta.actor: must be set")
	}
	issued := meta.GetIssuedAt()
	now := s.clock.Now()
	if err := s.keys.Check(now, issued); err != nil {
		return err
	}
	hash := payload.Sum()
	return s.inTx(ctx, func(q *store.Queries, tenantID id.ID) error {
		status, err := q.GetTenantStatus(ctx, tenantID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && status != "active") {
			return connect.NewError(connect.CodePermissionDenied, errors.New("tenant is unknown or not active"))
		}
		if err != nil {
			return err
		}
		if err := q.LockIdempotencyKey(ctx, store.LockIdempotencyKeyParams{TenantID: tenantID, IdempotencyKey: key}); err != nil {
			return err
		}
		stored, err := q.GetCommandOfKey(ctx, store.GetCommandOfKeyParams{
			IdempotencyKey: key, Since: pgtype.Timestamptz{Time: s.keys.Since(now), Valid: true},
		})
		if err == nil {
			if stored.CommandType != commandType || !bytes.Equal(stored.RequestHash, hash[:]) {
				return connect.NewError(connect.CodeAlreadyExists,
					errors.New("idempotency key was used before with another command or payload"))
			}
			return proto.Unmarshal(stored.Response, resp)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		out, err := fn(q, tenantID)
		if err != nil {
			return err
		}
		response, err := proto.Marshal(resp)
		if err != nil {
			return err
		}
		outcomeText := "accepted"
		if out.rejection != "" {
			outcomeText = "rejected"
		}
		commandID := id.NewAt(now)
		received := pgtype.Timestamptz{Time: now, Valid: true}
		err = q.InsertIdempotencyKey(ctx, store.InsertIdempotencyKeyParams{
			TenantID: tenantID, IdempotencyKey: key, ReceivedAt: received, CommandID: commandID,
		})
		if err != nil {
			return err
		}
		return q.InsertCommand(ctx, store.InsertCommandParams{
			TenantID:        tenantID,
			CommandID:       commandID,
			IdempotencyKey:  key,
			CommandType:     commandType,
			RequestHash:     hash[:],
			Outcome:         outcomeText,
			TransactionID:   out.transactionID,
			HoldID:          out.holdID,
			RejectionReason: optional(out.rejection),
			Response:        response,
			Actor:           meta.GetActor(),
			CorrelationID:   optional(meta.GetCorrelationId()),
			CausationID:     optional(meta.GetCausationId()),
			Traceparent:     optional(header.Get("Traceparent")),
			IssuedAt:        pgtype.Timestamptz{Time: issued.AsTime(), Valid: true},
			ReceivedAt:      received,
			AccountID:       out.rejectedBy,
		})
	})
}

func (s *service) CreateCalendar(ctx context.Context, req *connect.Request[ledgerv1.CreateCalendarRequest]) (*connect.Response[ledgerv1.CreateCalendarResponse], error) {
	m := req.Msg
	date, err := parseDate("current_business_date", m.GetCurrentBusinessDate())
	if err != nil {
		return nil, err
	}
	resp := &ledgerv1.CreateCalendarResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "CreateCalendar", requestHash("CreateCalendar").Date(date), resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			calendarID := id.New(s.clock)
			resp.CalendarId = calendarID.String()
			return outcome{}, q.InsertCalendar(ctx, store.InsertCalendarParams{
				TenantID: tenantID, CalendarID: calendarID, CurrentBusinessDate: pgtype.Date{Time: date, Valid: true},
			})
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) CreateAsset(ctx context.Context, req *connect.Request[ledgerv1.CreateAssetRequest]) (*connect.Response[ledgerv1.CreateAssetResponse], error) {
	m := req.Msg
	if m.GetCode() == "" {
		return nil, invalid("code: must be set")
	}
	class, err := enumText("class", "ASSET_CLASS_", m.GetClass())
	if err != nil {
		return nil, err
	}
	if m.GetScale() < 0 || m.GetScale() > 38 {
		return nil, invalid("scale: must be 0 to 38")
	}
	calendarID, err := parseID("calendar_id", m.GetCalendarId())
	if err != nil {
		return nil, err
	}
	hash := requestHash("CreateAsset").Str(m.GetCode()).Str(class).Int(int64(m.GetScale())).ID(calendarID)
	resp := &ledgerv1.CreateAssetResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "CreateAsset", hash, resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			assetID := id.New(s.clock)
			resp.AssetId = assetID.String()
			return outcome{}, q.InsertAsset(ctx, store.InsertAssetParams{
				TenantID: tenantID, AssetID: assetID, Code: m.GetCode(), Class: class, Scale: m.GetScale(), CalendarID: calendarID,
			})
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) SetAssetStatus(ctx context.Context, req *connect.Request[ledgerv1.SetAssetStatusRequest]) (*connect.Response[ledgerv1.SetAssetStatusResponse], error) {
	m := req.Msg
	assetID, err := parseID("asset_id", m.GetAssetId())
	if err != nil {
		return nil, err
	}
	status, err := enumText("status", "ASSET_STATUS_", m.GetStatus())
	if err != nil {
		return nil, err
	}
	resp := &ledgerv1.SetAssetStatusResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "SetAssetStatus", requestHash("SetAssetStatus").ID(assetID).Str(status), resp,
		func(q *store.Queries, _ id.ID) (outcome, error) {
			rows, err := q.SetAssetStatus(ctx, store.SetAssetStatusParams{AssetID: assetID, Status: status})
			if err == nil && rows == 0 {
				err = connect.NewError(connect.CodeNotFound, errors.New("asset not found"))
			}
			return outcome{}, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) CreateEntity(ctx context.Context, req *connect.Request[ledgerv1.CreateEntityRequest]) (*connect.Response[ledgerv1.CreateEntityResponse], error) {
	m := req.Msg
	if m.GetCode() == "" {
		return nil, invalid("code: must be set")
	}
	resp := &ledgerv1.CreateEntityResponse{}
	err := s.run(ctx, req.Header(), m.GetMeta(), "CreateEntity", requestHash("CreateEntity").Str(m.GetCode()), resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			entityID := id.New(s.clock)
			resp.EntityId = entityID.String()
			return outcome{}, q.InsertEntity(ctx, store.InsertEntityParams{TenantID: tenantID, EntityID: entityID, Code: m.GetCode()})
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) DefineMetadataField(ctx context.Context, req *connect.Request[ledgerv1.DefineMetadataFieldRequest]) (*connect.Response[ledgerv1.DefineMetadataFieldResponse], error) {
	m := req.Msg
	if m.GetField() == "" {
		return nil, invalid("field: must be set")
	}
	fieldType, err := enumText("type", "METADATA_TYPE_", m.GetType())
	if err != nil {
		return nil, err
	}
	classification, err := enumText("classification", "CLASSIFICATION_", m.GetClassification())
	if err != nil {
		return nil, err
	}
	hash := requestHash("DefineMetadataField").Str(m.GetField()).Str(fieldType).Str(classification)
	resp := &ledgerv1.DefineMetadataFieldResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "DefineMetadataField", hash, resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			return outcome{}, q.InsertMetadataField(ctx, store.InsertMetadataFieldParams{
				TenantID: tenantID, Field: m.GetField(), Type: fieldType, Classification: classification,
			})
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) OpenAccount(ctx context.Context, req *connect.Request[ledgerv1.OpenAccountRequest]) (*connect.Response[ledgerv1.OpenAccountResponse], error) {
	m := req.Msg
	entityID, err := parseID("entity_id", m.GetEntityId())
	if err != nil {
		return nil, err
	}
	assetID, err := parseID("asset_id", m.GetAssetId())
	if err != nil {
		return nil, err
	}
	normalSide, ok := directionText(m.GetNormalSide())
	if !ok {
		return nil, invalid("normal_side: not set or unknown")
	}
	checked := int64(0)
	if m.GetChecked() {
		checked = 1
	}
	resp := &ledgerv1.OpenAccountResponse{}
	hash := requestHash("OpenAccount").ID(entityID).ID(assetID).Int(checked).Str(normalSide)
	err = s.run(ctx, req.Header(), m.GetMeta(), "OpenAccount", hash, resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			status, err := q.GetAssetStatusForShare(ctx, assetID)
			if errors.Is(err, pgx.ErrNoRows) {
				return outcome{}, connect.NewError(connect.CodeNotFound, errors.New("asset not found"))
			}
			if err != nil {
				return outcome{}, err
			}
			if status != "active" {
				return outcome{}, connect.NewError(connect.CodeFailedPrecondition, errors.New("asset is not active"))
			}
			accountID := id.New(s.clock)
			resp.AccountId = accountID.String()
			err = q.InsertAccount(ctx, store.InsertAccountParams{
				TenantID: tenantID, AccountID: accountID, EntityID: entityID, AssetID: assetID, NormalSide: normalSide, Checked: m.GetChecked(),
				CreatedAt: pgtype.Timestamptz{Time: s.clock.Now(), Valid: true},
			})
			if err != nil {
				return outcome{}, err
			}
			return outcome{}, q.InsertBalance(ctx, store.InsertBalanceParams{TenantID: tenantID, AccountID: accountID})
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

const maxPostings = 1000

// parsePostings validates the postings of a request and adds them to its hash.
func parsePostings(in []*ledgerv1.PostingInput, hash *chain.Encoder) ([]posting.Posting, error) {
	if len(in) == 0 || len(in) > maxPostings {
		return nil, invalid("postings: must have 1 to %d entries", maxPostings)
	}
	hash.Int(int64(len(in)))
	postings := make([]posting.Posting, 0, len(in))
	for _, p := range in {
		out := posting.Posting{}
		var err error
		if out.AccountID, err = parseID("postings.account_id", p.GetAccountId()); err != nil {
			return nil, err
		}
		if out.EntityID, err = parseID("postings.entity_id", p.GetEntityId()); err != nil {
			return nil, err
		}
		if out.AssetID, err = parseID("postings.asset_id", p.GetAssetId()); err != nil {
			return nil, err
		}
		var ok bool
		if out.Direction, ok = directionText(p.GetDirection()); !ok {
			return nil, invalid("postings.direction: not set or unknown")
		}
		if out.Amount, err = parseAmount("postings.amount", p.GetAmount()); err != nil {
			return nil, err
		}
		if out.Amount.Sign() <= 0 {
			return nil, invalid("postings.amount: must be greater than 0")
		}
		if p.GetValueDate() != "" {
			date, err := parseDate("postings.value_date", p.GetValueDate())
			if err != nil {
				return nil, err
			}
			out.ValueDate = &date
		}
		if out.MinAvailable, err = parseFloor("postings.min_available", p.GetMinAvailable()); err != nil {
			return nil, err
		}
		if p.GetMinAvailable() != "" && out.Direction != posting.Debit {
			return nil, invalid("postings.min_available: only on a debit")
		}
		postings = append(postings, out)
		hash.ID(out.AccountID).ID(out.EntityID).ID(out.AssetID).Str(out.Direction).Str(p.GetAmount()).
			Str(p.GetValueDate()).Str(p.GetMinAvailable())
	}
	return postings, nil
}

// parseFloor reads an optional amount that must not be negative; empty is 0.
func parseFloor(field, s string) (money.Amount, error) {
	if s == "" {
		return money.Amount{}, nil
	}
	v, err := parseAmount(field, s)
	if err == nil && v.Sign() < 0 {
		err = invalid("%s: must not be negative", field)
	}
	return v, err
}

// hashMetadata adds a metadata map to a request hash.
func hashMetadata(hash *chain.Encoder, metadata map[string]string) {
	fields := slices.Sorted(maps.Keys(metadata))
	hash.Int(int64(len(fields)))
	for _, field := range fields {
		hash.Str(field).Str(metadata[field])
	}
}

// postingInput is the part of a posting.Input that comes from the meta.
func postingInput(header http.Header, meta *ledgerv1.CommandMeta, typeCode string) posting.Input {
	return posting.Input{
		IdempotencyKey: meta.GetIdempotencyKey(),
		TypeCode:       typeCode,
		Actor:          meta.GetActor(),
		CorrelationID:  optional(meta.GetCorrelationId()),
		CausationID:    optional(meta.GetCausationId()),
		Traceparent:    optional(header.Get("Traceparent")),
	}
}

func (s *service) PostTransaction(ctx context.Context, req *connect.Request[ledgerv1.PostTransactionRequest]) (*connect.Response[ledgerv1.PostTransactionResponse], error) {
	m := req.Msg
	if m.GetTypeCode() == "" {
		return nil, invalid("type_code: must be set")
	}
	in := postingInput(req.Header(), m.GetMeta(), m.GetTypeCode())
	in.Metadata = m.GetMetadata()
	hash := requestHash("PostTransaction").Str(m.GetTypeCode())
	var err error
	if in.Postings, err = parsePostings(m.GetPostings(), hash); err != nil {
		return nil, err
	}
	hashMetadata(hash, m.GetMetadata())
	// Unspecified is reject, and hashes as it.
	overdraw := "reject"
	if in.Force = m.GetOverdraw() == ledgerv1.Overdraw_OVERDRAW_FORCE; in.Force {
		overdraw = "force"
	}
	hash.Str(overdraw)

	resp := &ledgerv1.PostTransactionResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "PostTransaction", hash, resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			in.TenantID = tenantID
			res, err := posting.Post(ctx, q, s.clock, in)
			if err != nil {
				return outcome{}, err
			}
			if res.Rejection != "" {
				resp.RejectionReason = res.Rejection
				return outcome{rejection: res.Rejection, rejectedBy: res.RejectedBy}, nil
			}
			resp.TransactionId = res.TransactionID.String()
			resp.BookedAt = timestamppb.New(res.BookedAt)
			resp.Postings = toPostings(res.Postings)
			resp.Balances = toBalances(res.Balances)
			return outcome{transactionID: &res.TransactionID}, nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) ReverseTransaction(ctx context.Context, req *connect.Request[ledgerv1.ReverseTransactionRequest]) (*connect.Response[ledgerv1.ReverseTransactionResponse], error) {
	m := req.Msg
	transactionID, err := parseID("transaction_id", m.GetTransactionId())
	if err != nil {
		return nil, err
	}
	overdraw, err := enumText("overdraw", "OVERDRAW_", m.GetOverdraw())
	if err != nil {
		return nil, err
	}
	in := posting.ReverseInput{
		IdempotencyKey: m.GetMeta().GetIdempotencyKey(),
		Actor:          m.GetMeta().GetActor(),
		CorrelationID:  optional(m.GetMeta().GetCorrelationId()),
		CausationID:    optional(m.GetMeta().GetCausationId()),
		Traceparent:    optional(req.Header().Get("Traceparent")),
		TransactionID:  transactionID,
		Force:          m.GetOverdraw() == ledgerv1.Overdraw_OVERDRAW_FORCE,
	}
	resp := &ledgerv1.ReverseTransactionResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "ReverseTransaction", requestHash("ReverseTransaction").ID(transactionID).Str(overdraw), resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			in.TenantID = tenantID
			res, err := posting.Reverse(ctx, q, s.clock, in)
			if err != nil {
				return outcome{}, err
			}
			if res.Rejection != "" {
				resp.RejectionReason = res.Rejection
				return outcome{rejection: res.Rejection, rejectedBy: res.RejectedBy}, nil
			}
			resp.TransactionId = res.TransactionID.String()
			resp.BookedAt = timestamppb.New(res.BookedAt)
			resp.Postings = toPostings(res.Postings)
			resp.Balances = toBalances(res.Balances)
			return outcome{transactionID: &res.TransactionID}, nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *service) CloseDay(ctx context.Context, req *connect.Request[ledgerv1.CloseDayRequest]) (*connect.Response[ledgerv1.CloseDayResponse], error) {
	m := req.Msg
	calendarID, err := parseID("calendar_id", m.GetCalendarId())
	if err != nil {
		return nil, err
	}
	date, err := parseDate("business_date", m.GetBusinessDate())
	if err != nil {
		return nil, err
	}
	next, err := parseDate("next_business_date", m.GetNextBusinessDate())
	if err != nil {
		return nil, err
	}
	if !next.After(date) {
		return nil, invalid("next_business_date: must be later than business_date")
	}
	resp := &ledgerv1.CloseDayResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "CloseDay", requestHash("CloseDay").ID(calendarID).Date(date).Date(next), resp,
		func(q *store.Queries, tenantID id.ID) (outcome, error) {
			rejection, err := dayclose.Close(ctx, q, s.clock, tenantID, calendarID, date, next)
			if err != nil {
				return outcome{}, err
			}
			if resp.RejectionReason = rejection; rejection == "" {
				resp.CurrentBusinessDate = m.GetNextBusinessDate()
			}
			return outcome{rejection: rejection}, nil
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}
