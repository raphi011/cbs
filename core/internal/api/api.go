// Package api serves cbs.core.v1.CoreService. A command records an intent,
// calls the Ledger with the intent's key, and records the outcome; the
// command log makes it idempotent.
package api

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/api/gen/cbs/ledger/v1/ledgerv1connect"
	portsv1 "github.com/raphi011/cbs/api/gen/cbs/ports/v1"
	"github.com/raphi011/cbs/api/gen/cbs/ports/v1/portsv1connect"
	"github.com/raphi011/cbs/core/internal/accounts"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/commandlog"
	"github.com/raphi011/cbs/core/internal/intents"
	"github.com/raphi011/cbs/core/internal/outbox"
	"github.com/raphi011/cbs/core/internal/products"
	"github.com/raphi011/cbs/core/internal/scheduler"
	"github.com/raphi011/cbs/core/internal/tenants"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/idempotency"
	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/tenant"
)

type Service struct {
	router *tenant.Router
	clock  clock.Clock
	ledger ledgerv1connect.LedgerServiceClient
	hooks  portsv1connect.HookServiceClient // nil: no hook host, and every hook fails by its policy
	jobs   *scheduler.Queue
	limits Limits
}

// Limits bound the intent recovery and the replay of a command.
type Limits struct {
	RecoveryAge      time.Duration // how long an intent is pending before recovery takes it
	RecoveryAttempts int           // failed passes after which an intent is stuck
	Keys             idempotency.Window
}

func New(router *tenant.Router, c clock.Clock, ledger ledgerv1connect.LedgerServiceClient, hookHost portsv1connect.HookServiceClient, jobs *scheduler.Queue, limits Limits) *Service {
	return &Service{router: router, clock: c, ledger: ledger, hooks: hookHost, jobs: jobs, limits: limits}
}

// Handler returns the path and the HTTP handler of the CoreService.
// authenticate names the caller of a request, or returns the Connect error
// to answer with. The caller's role must allow the operation; the tenant of
// the request is the caller's. The options are those of the Connect
// handler, such as interceptors.
func (s *Service) Handler(authenticate func(*http.Request) (authz.Staff, error), opts ...connect.HandlerOption) (string, http.Handler) {
	prefix, h := corev1connect.NewCoreServiceHandler(s, opts...)
	errs := connect.NewErrorWriter()
	return prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		staff, err := authenticate(r)
		if err == nil && !authz.Allowed(staff.Role, path.Base(r.URL.Path)) {
			err = connect.NewError(connect.CodePermissionDenied, fmt.Errorf("a %s may not call this operation", staff.Role))
		}
		if err != nil {
			_ = errs.Write(w, r, err)
			return
		}
		h.ServeHTTP(w, r.WithContext(authz.With(tenant.With(r.Context(), staff.TenantID), staff)))
	})
}

// ServiceActor starts the actor of what a service does, before the name in
// its certificate.
const ServiceActor = "service:"

// ServiceHandler returns the path and the HTTP handler of the CoreService
// for the platform's own services. It must run behind a listener with
// mutual TLS and mtls.Allow, which says which caller may call which
// operation: the caller is the name in the certificate, its tenant is in
// the request's header, and typeCodes lists per caller the prefixes of the
// type codes it may book.
func (s *Service) ServiceHandler(typeCodes map[string][]string, opts ...connect.HandlerOption) (string, http.Handler) {
	prefix, h := corev1connect.NewCoreServiceHandler(s, opts...)
	errs := connect.NewErrorWriter()
	return prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := mtls.Caller(r)
		tenantID, err := tenant.HeaderResolver{}.Resolve(r)
		if caller == "" || err != nil {
			_ = errs.Write(w, r, connect.NewError(connect.CodeUnauthenticated, errors.New("a certificate and a tenant are needed")))
			return
		}
		h.ServeHTTP(w, r.WithContext(authz.With(tenant.With(r.Context(), tenantID), authz.Staff{
			Subject: ServiceActor + caller, TenantID: tenantID, Service: true, TypeCodes: typeCodes[caller], AllEntities: true,
		})))
	})
}

// Recover completes the intents that have been pending for at least minAge:
// a command whose caller never saw the outcome, because Core or the Ledger
// went away in between. One that fails in too many passes is stuck.
func (s *Service) Recover(ctx context.Context, minAge time.Duration) (completed int, err error) {
	return intents.Recover(ctx, s.router, s.clock, minAge, s.limits.RecoveryAttempts, func(ctx context.Context, in intents.Intent) error {
		_, err := s.complete(ctx, in)
		return err
	}, func(ctx context.Context, tx pgx.Tx, in intents.Intent) error {
		// About the account, if the command names one: its consumers are
		// the ones who wait.
		aggregate, account := in.IntentID, ""
		var entityID *id.ID
		if in.AccountID != nil {
			aggregate, account = *in.AccountID, in.AccountID.String()
			entity, err := accountEntity(ctx, tx, *in.AccountID)
			if err != nil {
				return err
			}
			entityID = &entity
		}
		return s.emit(ctx, tx, in.TenantID, aggregate, entityID, originOf(in), func(e *eventsv1.Event) {
			e.Payload = &eventsv1.Event_CommandIntentStuck{CommandIntentStuck: &eventsv1.CommandIntentStuck{
				IntentId: in.IntentID.String(), CommandType: in.CommandType, AccountId: account, Attempts: int32(s.limits.RecoveryAttempts),
			}}
		})
	})
}

// emit appends an event about an aggregate to the outbox. tx is the
// transaction of the change the event describes. entityID is the legal
// entity the event belongs to; nil for an event of the whole tenant.
func (s *Service) emit(ctx context.Context, tx pgx.Tx, tenantID, aggregateID id.ID, entityID *id.ID, from outbox.Origin, payload func(*eventsv1.Event)) error {
	return outbox.Append(ctx, tx, s.clock, tenantID, aggregateID, from, func(e *eventsv1.Event) {
		if entityID != nil {
			e.EntityId = entityID.String()
		}
		payload(e)
	})
}

// emitAccount appends an event to the stream of an account, with the
// account's entity.
func (s *Service) emitAccount(ctx context.Context, tx pgx.Tx, tenantID, accountID id.ID, from outbox.Origin, payload func(*eventsv1.Event)) error {
	entityID, err := accountEntity(ctx, tx, accountID)
	if err != nil {
		return err
	}
	return s.emit(ctx, tx, tenantID, accountID, &entityID, from, payload)
}

// accountEntity is the entity of an account. One that is still being opened has
// no ledger account yet: its entity is its product's, which the opening
// asks the Ledger for.
func accountEntity(ctx context.Context, tx pgx.Tx, accountID id.ID) (id.ID, error) {
	a, err := accounts.Get(ctx, tx, accountID)
	if !errors.Is(err, accounts.ErrNotFound) {
		return a.EntityID, err
	}
	productID, err := accounts.ProductOf(ctx, tx, accountID)
	if err != nil {
		return id.ID{}, err
	}
	return products.Entity(ctx, tx, productID)
}

// origin is the command of a request, for its events.
func origin(ctx context.Context, header http.Header, meta *corev1.CommandMeta) outbox.Origin {
	return outbox.Origin{
		Actor: authz.From(ctx).Subject, CorrelationID: meta.GetCorrelationId(),
		CausationID: meta.GetIdempotencyKey(), Traceparent: header.Get("Traceparent"),
	}
}

// originOf is the command of an intent, for the events of its outcome.
func originOf(in intents.Intent) outbox.Origin {
	from := outbox.Origin{Actor: in.Actor, CausationID: in.IdempotencyKey}
	if in.CorrelationID != nil {
		from.CorrelationID = *in.CorrelationID
	}
	if in.Traceparent != nil {
		from.Traceparent = *in.Traceparent
	}
	return from
}

// inTx runs fn in one transaction of the request's tenant. An error that is
// not a Connect error is logged and answered without its text.
func (s *Service) inTx(ctx context.Context, fn func(tx pgx.Tx, tenantID id.ID) error) error {
	tenantID, _ := tenant.From(ctx)
	err := s.router.InTx(ctx, func(tx pgx.Tx) error { return fn(tx, tenantID) })
	var connectErr *connect.Error
	switch {
	case err == nil || errors.As(err, &connectErr):
		return err
	case errors.Is(err, tenant.ErrNoTenant):
		return connect.NewError(connect.CodeUnauthenticated, err)
	}
	slog.ErrorContext(ctx, "core: request failed", "error", err)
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

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

const maxKeyLen = 255

// kind is what Core does with the Ledger's answer to one type of command.
// Both steps work from the stored intent alone, so the recovery job can run
// them without the original request.
type kind struct {
	call
	// apply records the answer in Core's tables and builds the response of
	// the command. It runs in the transaction that writes the command log.
	apply func(ctx context.Context, s *Service, tx pgx.Tx, in intents.Intent, answer proto.Message) (resp proto.Message, rejection string, err error)
}

// call is one operation of the Ledger, by its serialised forms.
type call struct {
	// send repeats the stored Ledger request.
	send func(ctx context.Context, ledger ledgerv1connect.LedgerServiceClient, request []byte) (proto.Message, error)
	// decode reads the answer as the Ledger stored it with the command.
	decode func(response []byte) (proto.Message, error)
}

func send[Req, Resp any](method func(ledgerv1connect.LedgerServiceClient, context.Context, *connect.Request[Req]) (*connect.Response[Resp], error)) call {
	return call{
		send: func(ctx context.Context, ledger ledgerv1connect.LedgerServiceClient, request []byte) (proto.Message, error) {
			req := new(Req)
			if err := proto.Unmarshal(request, any(req).(proto.Message)); err != nil {
				return nil, err
			}
			resp, err := method(ledger, ctx, connect.NewRequest(req))
			if err != nil {
				return nil, err
			}
			return any(resp.Msg).(proto.Message), nil
		},
		decode: func(response []byte) (proto.Message, error) {
			resp := any(new(Resp)).(proto.Message)
			return resp, proto.Unmarshal(response, resp)
		},
	}
}

// kinds is keyed by what an intent executes: the command type, or for
// Approve the type of the approved command.
var kinds = map[string]kind{
	"OpenAccount":             {send(ledgerv1connect.LedgerServiceClient.OpenAccount), applyOpenAccount},
	"PostTransaction":         {send(ledgerv1connect.LedgerServiceClient.PostTransaction), applyPostTransaction},
	"PostManualAdjustment":    {send(ledgerv1connect.LedgerServiceClient.PostTransaction), applyManualAdjustment},
	"BlockAccount":            {send(ledgerv1connect.LedgerServiceClient.SetAccountConstraints), applyConstraints},
	"UnblockAccount":          {send(ledgerv1connect.LedgerServiceClient.SetAccountConstraints), applyConstraints},
	"FreezeAccount":           {send(ledgerv1connect.LedgerServiceClient.SetAccountConstraints), applyConstraints},
	"UnfreezeAccount":         {send(ledgerv1connect.LedgerServiceClient.SetAccountConstraints), applyConstraints},
	"SetOverdraftLimit":       {send(ledgerv1connect.LedgerServiceClient.SetAccountConstraints), applyConstraints},
	"CloseAccount":            {send(ledgerv1connect.LedgerServiceClient.SetAccountConstraints), applyConstraints},
	"CompleteClosure":         {send(ledgerv1connect.LedgerServiceClient.CloseAccount), applyCompleteClosure},
	"ChargeFee":               {send(ledgerv1connect.LedgerServiceClient.PostTransaction), applyChargeFee},
	"AddAsset":                {send(ledgerv1connect.LedgerServiceClient.CreateAsset), applyAddAsset},
	"SetAssetStatus":          {send(ledgerv1connect.LedgerServiceClient.SetAssetStatus), applySetAssetStatus},
	"CreateEntity":            {send(ledgerv1connect.LedgerServiceClient.CreateEntity), applyCreateEntity},
	"CreateHold":              {send(ledgerv1connect.LedgerServiceClient.CreateHold), applyCreateHold},
	"CaptureHold":             {send(ledgerv1connect.LedgerServiceClient.CaptureHold), applyCaptureHold},
	"ReleaseHold":             {send(ledgerv1connect.LedgerServiceClient.ReleaseHold), applyReleaseHold},
	"PostInternalTransaction": {send(ledgerv1connect.LedgerServiceClient.PostTransaction), applyPostInternalTransaction},
	"OpenSuspenseItem":        {send(ledgerv1connect.LedgerServiceClient.PostTransaction), applyOpenSuspenseItem},
	"ClearSuspenseItem":       {send(ledgerv1connect.LedgerServiceClient.PostTransaction), applyClearSuspenseItem},
}

// prepared is what a command decided before any Ledger call.
type prepared struct {
	accountID *id.ID
	// rejection, if set, ends the command here, and so does a command that
	// asks nothing of the Ledger; the handler has filled the response.
	// Otherwise ledgerRequest is sent.
	rejection     string
	ledgerRequest proto.Message
	// executes is the key in kinds; empty: the command type.
	executes string
	// hookRequest is what the pre-commit hook of the command's type code is
	// asked before the Ledger, under the policy of version hookPolicy. Both
	// nil: the type has no hook.
	hookRequest *portsv1.PreCommitRequest
	hookPolicy  *int32
	// divertRequest is sent to the Ledger in place of ledgerRequest if the
	// hook vetoes under a policy that diverts.
	divertRequest proto.Message
}

// run executes a command once per idempotency key. In one transaction it
// looks the key up and, if it is new, lets prepare decide: a rejection, and
// a command that needs no Ledger call, is logged at once; anything else
// becomes an intent. The intent is then
// completed outside that transaction. A replay returns the stored response;
// a replay of a command whose intent is still pending completes it.
//
// The issue time is checked before anything else (ch. 10): a command that
// passes still finds its key among those of the window and its margin.
func (s *Service) run(
	ctx context.Context, header http.Header, meta *corev1.CommandMeta, commandType string, hash []byte, resp proto.Message,
	prepare func(tx pgx.Tx, tenantID id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error),
) error {
	key := meta.GetIdempotencyKey()
	if key == "" || len(key) > maxKeyLen {
		return invalid("meta.idempotency_key: must have 1 to %d bytes", maxKeyLen)
	}
	at := s.clock.Now()
	if err := s.limits.Keys.Check(at, meta.GetIssuedAt()); err != nil {
		return err
	}
	issued := pgtype.Timestamptz{Time: meta.GetIssuedAt().AsTime(), Valid: true}
	actor := authz.From(ctx).Subject
	var response []byte
	var pending *intents.Intent
	err := s.inTx(ctx, func(tx pgx.Tx, tenantID id.ID) error {
		if active, err := tenants.Active(ctx, tx, tenantID); err != nil {
			return err
		} else if !active {
			return connect.NewError(connect.CodePermissionDenied, errors.New("tenant is unknown or not active"))
		}
		if err := commandlog.Lock(ctx, tx, tenantID, key); err != nil {
			return err
		}
		used := connect.NewError(connect.CodeAlreadyExists, errors.New("idempotency key was used before with another command or payload"))
		commandID, replay, err := commandlog.OfKey(ctx, tx, key, s.limits.Keys.Since(at))
		if err != nil {
			return err
		}
		if replay {
			if entry, found, err := commandlog.Get(ctx, tx, commandID); err != nil {
				return err
			} else if found {
				if entry.CommandType != commandType || !bytes.Equal(entry.RequestHash, hash) {
					return used
				}
				response = entry.Response
				return nil
			}
			// No outcome yet: the key's command is an intent.
			in, found, err := intents.Get(ctx, tx, commandID)
			switch {
			case err != nil:
				return err
			case !found:
				return fmt.Errorf("idempotency key %q: command %s has neither a log row nor an intent", key, commandID)
			}
			switch {
			case in.CommandType != commandType || !bytes.Equal(in.RequestHash, hash):
				return used
			case in.Status == intents.StatusStuck:
				// Not sent again from here: it could execute long after it was asked.
				return connect.NewError(connect.CodeUnavailable,
					errors.New("the command is recorded but its outcome is not known; it waits for repair in the stuck-intent queue"))
			case in.Status == intents.StatusFailed:
				return connect.NewError(connect.CodeAborted,
					errors.New("the command failed: the Ledger never executed it. Send it again as a new command"))
			}
			pending = &in
			return nil
		}

		now := pgtype.Timestamptz{Time: at, Valid: true}
		// Also the command's id in the log, with or without an intent.
		intentID := id.NewAt(at)
		p, err := prepare(tx, tenantID, &ledgerv1.CommandMeta{
			IdempotencyKey: intents.LedgerKey(intentID), Actor: actor,
			CorrelationId: meta.GetCorrelationId(), CausationId: key,
			// The intent's time: recovery resends the stored request, so
			// the Ledger refuses it once it is older than its window.
			IssuedAt: timestamppb.New(now.Time),
		})
		if err != nil {
			return err
		}
		// After prepare, which found the account, and before anything is
		// kept: a refusal here leaves no trace of the command.
		if err := commandEntitled(ctx, tx, commandType, p.accountID); err != nil {
			return err
		}
		if err := commandlog.InsertKey(ctx, tx, tenantID, key, at, intentID); err != nil {
			return err
		}
		if p.rejection != "" || p.ledgerRequest == nil {
			if response, err = proto.Marshal(resp); err != nil {
				return err
			}
			outcome := "accepted"
			if p.rejection != "" {
				outcome = "rejected"
			}
			return commandlog.Insert(ctx, tx, commandlog.New{
				TenantID: tenantID, CommandID: intentID, IdempotencyKey: key, CommandType: commandType, RequestHash: hash,
				Outcome: outcome, RejectionReason: optional(p.rejection), Response: response, AccountID: p.accountID,
				Actor: actor, CorrelationID: optional(meta.GetCorrelationId()),
				Traceparent: optional(header.Get("Traceparent")), IssuedAt: issued, ReceivedAt: now,
			})
		}
		request, err := proto.Marshal(p.ledgerRequest)
		if err != nil {
			return err
		}
		var hookRequest, divertRequest []byte
		if p.hookRequest != nil {
			if hookRequest, err = proto.Marshal(p.hookRequest); err != nil {
				return err
			}
		}
		if p.divertRequest != nil {
			if divertRequest, err = proto.Marshal(p.divertRequest); err != nil {
				return err
			}
		}
		in := intents.Intent{
			TenantID: tenantID, IntentID: intentID, IdempotencyKey: key, CommandType: commandType, RequestHash: hash,
			AccountID: p.accountID, LedgerRequest: request, Status: intents.StatusPending, Actor: actor,
			CorrelationID: optional(meta.GetCorrelationId()), Traceparent: optional(header.Get("Traceparent")), CreatedAt: now,
			IssuedAt: issued, DivertRequest: divertRequest,
			Executes: cmp.Or(p.executes, commandType), HookRequest: hookRequest, HookPolicyVersion: p.hookPolicy,
		}
		pending = &in
		return intents.Insert(ctx, tx, intents.New{
			TenantID: in.TenantID, IntentID: in.IntentID, IdempotencyKey: in.IdempotencyKey, CommandType: in.CommandType,
			RequestHash: in.RequestHash, AccountID: in.AccountID, LedgerRequest: in.LedgerRequest, Actor: in.Actor,
			CorrelationID: in.CorrelationID, Traceparent: in.Traceparent, CreatedAt: in.CreatedAt, Executes: in.Executes,
			HookRequest: in.HookRequest, HookPolicyVersion: in.HookPolicyVersion, IssuedAt: in.IssuedAt, DivertRequest: in.DivertRequest,
		})
	})
	if err != nil {
		return err
	}
	if pending != nil {
		if response, err = s.complete(ctx, *pending); err != nil {
			slog.ErrorContext(ctx, "core: intent not completed", "intent_id", pending.IntentID, "error", err)
			return connect.NewError(connect.CodeUnavailable,
				errors.New("the command is recorded but its outcome is not known yet; repeat it with the same idempotency key"))
		}
	}
	return proto.Unmarshal(response, resp)
}

// complete sends the intent's Ledger request, which the Ledger executes once
// however often it arrives, and records the outcome: the command log row and
// the intent as done, in one transaction. It returns the stored response.
// An intent with a hook asks the hook first; what the hook stops is
// recorded as rejected and not sent.
func (s *Service) complete(ctx context.Context, in intents.Intent) (response []byte, err error) {
	k, ok := kinds[in.Executes]
	if !ok {
		return nil, fmt.Errorf("intent %s: unknown command type %q", in.IntentID, in.Executes)
	}
	var answer proto.Message
	if in.HookRequest != nil {
		rejection, err := s.screen(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("intent %s: hook: %w", in.IntentID, err)
		}
		switch {
		case rejection == screeningVetoed && in.DivertRequest != nil:
			// The money is already at the bank: booked to screening
			// suspense instead, under the intent's own Ledger key, which the
			// vetoed request never uses.
			if answer, err = k.send(ctx, s.ledger, in.DivertRequest); err != nil {
				return nil, fmt.Errorf("intent %s: ledger: %w", in.IntentID, err)
			}
		case rejection != "":
			answer = refused[in.Executes](rejection)
		}
	}
	if answer == nil {
		if answer, err = k.send(ctx, s.ledger, in.LedgerRequest); err != nil {
			return nil, fmt.Errorf("intent %s: ledger: %w", in.IntentID, err)
		}
	}
	err = s.router.InTx(ctx, func(tx pgx.Tx) (err error) {
		response, err = s.record(ctx, tx, k, in, answer)
		return err
	})
	return response, err
}

// record writes the outcome of an intent, given the Ledger's answer: what
// the command changes in Core, the command log row and the intent as done.
// It returns the stored response.
func (s *Service) record(ctx context.Context, tx pgx.Tx, k kind, in intents.Intent, answer proto.Message) ([]byte, error) {
	if err := commandlog.Lock(ctx, tx, in.TenantID, in.IdempotencyKey); err != nil {
		return nil, err
	}
	// Someone else completed it in the meantime: a replay, or the
	// recovery job.
	if entry, found, err := commandlog.Get(ctx, tx, in.IntentID); err != nil || found {
		return entry.Response, err
	}
	// The intent before the sequence of its aggregate, as the recovery
	// locks them when it gives up.
	if _, _, err := intents.Lock(ctx, tx, in.IntentID); err != nil {
		return nil, err
	}
	resp, rejection, err := k.apply(ctx, s, tx, in, answer)
	if err != nil {
		return nil, err
	}
	response, err := proto.Marshal(resp)
	if err != nil {
		return nil, err
	}
	outcome := "accepted"
	if rejection != "" {
		outcome = "rejected"
	}
	err = commandlog.Insert(ctx, tx, commandlog.New{
		TenantID: in.TenantID, CommandID: in.IntentID, IdempotencyKey: in.IdempotencyKey, CommandType: in.CommandType, RequestHash: in.RequestHash,
		Outcome: outcome, RejectionReason: optional(rejection), Response: response, AccountID: in.AccountID,
		IntentID: &in.IntentID, Actor: in.Actor, CorrelationID: in.CorrelationID, Traceparent: in.Traceparent,
		IssuedAt: in.IssuedAt, ReceivedAt: in.CreatedAt,
	})
	if err != nil {
		return nil, err
	}
	return response, intents.Done(ctx, tx, in.IntentID, s.clock.Now())
}

// ledgerUnavailable answers a query the Ledger did not answer, without the
// Ledger's error text.
func ledgerUnavailable(ctx context.Context, err error) error {
	slog.ErrorContext(ctx, "core: ledger query failed", "error", err)
	return connect.NewError(connect.CodeUnavailable, errors.New("the ledger did not answer"))
}
