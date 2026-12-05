package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/core/internal/accounts"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/calendar"
	"github.com/raphi011/cbs/core/internal/commandlog"
	"github.com/raphi011/cbs/core/internal/entities"
	"github.com/raphi011/cbs/core/internal/fees"
	"github.com/raphi011/cbs/core/internal/intents"
	"github.com/raphi011/cbs/core/internal/outbox"
	"github.com/raphi011/cbs/core/internal/postingrules"
	"github.com/raphi011/cbs/core/internal/readaudit"
	"github.com/raphi011/cbs/core/internal/scheduler"
	"github.com/raphi011/cbs/core/internal/tenants"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
)

// schedulerActor is the actor of what a job does, in Core and at the Ledger.
const schedulerActor = "core:scheduler"

// The Service is the scheduler's work.
var _ scheduler.Work = (*Service)(nil)

func (s *Service) RecoverIntents(ctx context.Context) error {
	_, err := s.Recover(ctx, s.limits.RecoveryAge)
	return err
}

// Due lists, over all active tenants, the calendars whose business date has
// reached its cut-off, the accounts that may owe a fee, the accounts that
// are closing, and the tenants with an entity that lacks an internal account
// or waits to become active.
func (s *Service) Due(ctx context.Context) (
	closes []scheduler.CloseDay, charges []scheduler.ChargeFee, closures []scheduler.CompleteClosure, openings []scheduler.OpenInternalAccounts, err error,
) {
	now := s.clock.Now()
	for _, pool := range s.router.Pools() {
		tenantIDs, err := tenants.ListActive(ctx, pool)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		for _, tenantID := range tenantIDs {
			if s.router.Pool(tenantID) != pool {
				continue
			}
			err := s.router.InTx(tenant.With(ctx, tenantID), func(tx pgx.Tx) error {
				calendars, err := calendar.List(ctx, tx)
				if err != nil {
					return err
				}
				for _, c := range calendars {
					closesAt, err := calendar.ClosesAt(c)
					if err != nil {
						return err
					}
					if !now.Before(closesAt) {
						closes = append(closes, scheduler.CloseDay{
							TenantID: tenantID.String(), CalendarID: c.CalendarID.String(),
							BusinessDate: c.CurrentBusinessDate.Time.Format(time.DateOnly),
						})
					}
				}
				owing, err := fees.Due(ctx, tx)
				if err != nil {
					return err
				}
				for _, accountID := range owing {
					charges = append(charges, scheduler.ChargeFee{TenantID: tenantID.String(), AccountID: accountID.String()})
				}
				closing, err := accounts.ListClosing(ctx, tx)
				if err != nil {
					return err
				}
				for _, accountID := range closing {
					closures = append(closures, scheduler.CompleteClosure{TenantID: tenantID.String(), AccountID: accountID.String()})
				}
				unfinished, err := entities.Unfinished(ctx, tx)
				if err != nil {
					return err
				}
				missing, err := postingrules.Missing(ctx, tx)
				if len(unfinished)+len(missing) > 0 {
					openings = append(openings, scheduler.OpenInternalAccounts{TenantID: tenantID.String()})
				}
				return err
			})
			if err != nil {
				return nil, nil, nil, nil, err
			}
		}
	}
	return closes, charges, closures, openings, nil
}

// CloseDay closes the job's business date at the Ledger and moves Core's
// calendar on. The Ledger's key is fixed by calendar and date, so the job
// can run any number of times; one for a date that is closed does nothing.
// It is not a command of the API: the job's row is its record until the
// Ledger has answered.
func (s *Service) CloseDay(ctx context.Context, job scheduler.CloseDay) error {
	tenantID, err := id.Parse(job.TenantID)
	if err != nil {
		return err
	}
	calendarID, err := id.Parse(job.CalendarID)
	if err != nil {
		return err
	}
	closing, err := time.Parse(time.DateOnly, job.BusinessDate)
	if err != nil {
		return err
	}
	ctx = tenant.With(ctx, tenantID)
	var next time.Time
	err = s.router.InTx(ctx, func(tx pgx.Tx) error {
		c, found, err := calendar.Lock(ctx, tx, calendarID)
		if err != nil || !found || !c.CurrentBusinessDate.Time.Equal(closing) {
			return err
		}
		if closesAt, err := calendar.ClosesAt(c); err != nil || s.clock.Now().Before(closesAt) {
			return err
		}
		next, err = calendar.Next(ctx, tx, c)
		return err
	})
	if err != nil || next.IsZero() {
		return err
	}
	key := "core:close-day:" + job.CalendarID + ":" + job.BusinessDate
	resp, err := s.ledger.CloseDay(ctx, connect.NewRequest(&ledgerv1.CloseDayRequest{
		// Issued at each attempt: the key is fixed by calendar and date,
		// and a close of a date that is not current is rejected (D49).
		Meta:       &ledgerv1.CommandMeta{IdempotencyKey: key, Actor: schedulerActor, IssuedAt: timestamppb.New(s.clock.Now())},
		CalendarId: job.CalendarID, BusinessDate: job.BusinessDate, NextBusinessDate: next.Format(time.DateOnly),
	}))
	if err != nil {
		return fmt.Errorf("ledger: %w", err)
	}
	if rejection := resp.Msg.GetRejectionReason(); rejection != "" {
		return fmt.Errorf("the Ledger refused to close %s: %s", job.BusinessDate, rejection)
	}
	err = s.router.InTx(ctx, func(tx pgx.Tx) error {
		advanced, err := calendar.Advance(ctx, tx, calendarID, closing, next, s.clock.Now())
		if err != nil || !advanced {
			return err
		}
		return s.emit(ctx, tx, tenantID, calendarID, nil, outbox.Origin{Actor: schedulerActor, CausationID: key}, func(e *eventsv1.Event) {
			e.Payload = &eventsv1.Event_BusinessDayClosed{BusinessDayClosed: &eventsv1.BusinessDayClosed{
				CalendarId: job.CalendarID, BusinessDate: job.BusinessDate, NextBusinessDate: next.Format(time.DateOnly),
			}}
		})
	})
	if err == nil {
		slog.InfoContext(ctx, "core: day closed", "tenant_id", tenantID, "calendar_id", calendarID,
			"business_date", job.BusinessDate, "next_business_date", next.Format(time.DateOnly))
	}
	return err
}

// Closure sends the CompleteClosure command for an account that is
// closing, once the Ledger shows a zero balance and no hold. Until then, and
// while an earlier attempt has no outcome, it does nothing: the dispatch
// asks again.
func (s *Service) Closure(ctx context.Context, job scheduler.CompleteClosure, key string) error {
	tenantID, err := id.Parse(job.TenantID)
	if err != nil {
		return err
	}
	accountID, err := id.Parse(job.AccountID)
	if err != nil {
		return err
	}
	ctx = authz.With(tenant.With(ctx, tenantID), authz.Staff{Subject: schedulerActor, TenantID: tenantID, AllEntities: true})
	var ledgerAccount string
	err = s.router.InTx(ctx, func(tx pgx.Tx) error {
		a, err := accounts.Get(ctx, tx, accountID)
		if errors.Is(err, accounts.ErrNotFound) || err == nil && a.Status != accounts.StatusClosing {
			return nil
		}
		if err != nil {
			return err
		}
		if busy, err := intents.PendingOn(ctx, tx, accountID, []string{"CompleteClosure"}); err != nil || busy {
			return err
		}
		// Its last fee first: the command would refuse.
		if _, due, err := s.nextFee(ctx, tx, tenantID, a, nil); err != nil || due {
			return err
		}
		ledgerAccount = a.LedgerAccountID.String()
		return nil
	})
	if err != nil || ledgerAccount == "" {
		return err
	}
	balances, err := s.ledger.GetBalances(ctx, connect.NewRequest(&ledgerv1.GetBalancesRequest{AccountIds: []string{ledgerAccount}}))
	if err != nil || len(balances.Msg.GetBalances()) != 1 {
		return fmt.Errorf("ledger: balance: %w", err)
	}
	if balances.Msg.GetBalances()[0].GetBooked() != "0" {
		return nil
	}
	holds, err := s.ledger.ListHolds(ctx, connect.NewRequest(&ledgerv1.ListHoldsRequest{AccountId: ledgerAccount}))
	if err != nil {
		return fmt.Errorf("ledger: holds: %w", err)
	}
	if len(holds.Msg.GetHolds()) > 0 {
		return nil
	}
	_, err = s.CompleteClosure(ctx, connect.NewRequest(&corev1.CompleteClosureRequest{
		Meta: &corev1.CommandMeta{IdempotencyKey: key, IssuedAt: timestamppb.New(s.clock.Now())}, AccountId: job.AccountID,
	}))
	// The command is recorded as an intent: the recovery completes it, or
	// hands it to the stuck-intent queue. Not this job's failure.
	if connect.CodeOf(err) == connect.CodeUnavailable {
		return nil
	}
	return err
}

func (s *Service) ListStuckIntents(ctx context.Context, _ *connect.Request[corev1.ListStuckIntentsRequest]) (*connect.Response[corev1.ListStuckIntentsResponse], error) {
	out := &corev1.ListStuckIntentsResponse{}
	err := s.inTx(ctx, func(tx pgx.Tx, tenantID id.ID) error {
		list, err := intents.ListStuck(ctx, tx)
		if err != nil {
			return err
		}
		for _, in := range list {
			// Shown to those who may resolve it.
			if err := commandEntitled(ctx, tx, "ResolveIntent", in.AccountID); connect.CodeOf(err) == connect.CodePermissionDenied {
				continue
			} else if err != nil {
				return err
			}
			item := &corev1.StuckIntent{
				IntentId: in.IntentID.String(), CommandType: in.CommandType, Executes: in.Executes, Actor: in.Actor,
				CreatedAt: timestamppb.New(in.CreatedAt.Time), Attempts: in.Attempts,
			}
			if in.LastError != nil {
				item.LastError = *in.LastError
			}
			if in.AccountID != nil {
				item.AccountId = in.AccountID.String()
				if err := s.read(ctx, tx, tenantID, "ListStuckIntents", *in.AccountID); err != nil {
					return err
				}
			}
			out.Intents = append(out.Intents, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

// read records that the caller was shown the account.
func (s *Service) read(ctx context.Context, tx pgx.Tx, tenantID id.ID, operation string, accountID id.ID) error {
	return readaudit.Record(ctx, tx, tenantID, id.New(s.clock), s.clock.Now(), authz.From(ctx).Subject, operation, accountID)
}

// ResolveIntent ends a stuck intent with what the Ledger knows of it. The
// Ledger is asked for the command of the intent's key and never sent the
// command again: it could execute long after it was asked.
func (s *Service) ResolveIntent(ctx context.Context, req *connect.Request[corev1.ResolveIntentRequest]) (*connect.Response[corev1.ResolveIntentResponse], error) {
	m := req.Msg
	intentID, err := parseID("intent_id", m.GetIntentId())
	if err != nil {
		return nil, err
	}
	// Asked before the transaction that resolves: nothing sends a stuck
	// intent to the Ledger in between.
	var asked bool
	var answer proto.Message // stays nil if the Ledger never saw the command
	var executes, key string
	err = s.inTx(ctx, func(tx pgx.Tx, _ id.ID) error {
		in, found, err := intents.Lock(ctx, tx, intentID)
		if found && in.Status == intents.StatusStuck {
			asked, executes, key = true, in.Executes, in.IdempotencyKey
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	k := kinds[executes]
	if asked {
		got, err := s.ledger.GetCommand(ctx, connect.NewRequest(&ledgerv1.GetCommandRequest{IdempotencyKey: intents.LedgerKey(intentID)}))
		switch {
		case connect.CodeOf(err) == connect.CodeNotFound:
		case err != nil:
			return nil, ledgerUnavailable(ctx, err)
		default:
			if answer, err = k.decode(got.Msg.GetResponse()); err != nil {
				return nil, ledgerUnavailable(ctx, err)
			}
		}
	}
	resp := &corev1.ResolveIntentResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "ResolveIntent", commandlog.Hash("ResolveIntent", intentID.String()), resp,
		func(tx pgx.Tx, tenantID id.ID, _ *ledgerv1.CommandMeta) (prepared, error) {
			// The command's key before its intent, as record locks them.
			if asked {
				if err := commandlog.Lock(ctx, tx, tenantID, key); err != nil {
					return prepared{}, err
				}
			}
			in, found, err := intents.Lock(ctx, tx, intentID)
			switch {
			case err != nil:
				return prepared{}, err
			case !found:
				resp.RejectionReason = "intent_not_found"
			case in.Status != intents.StatusStuck:
				resp.RejectionReason = "intent_not_stuck"
			case !asked:
				return prepared{}, connect.NewError(connect.CodeAborted, errors.New("the intent became stuck just now; repeat the command"))
			case answer != nil:
				resp.Resolution = "confirmed"
				_, err = s.record(ctx, tx, k, in, answer)
			default:
				resp.Resolution = "failed"
				err = intents.Fail(ctx, tx, intentID, s.clock.Now())
			}
			if resp.Resolution != "" && err == nil {
				slog.InfoContext(ctx, "core: stuck intent resolved", "intent_id", intentID, "tenant_id", tenantID, "resolution", resp.Resolution)
			}
			return prepared{accountID: in.AccountID, rejection: resp.RejectionReason}, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// ListFailedJobs is the queue of the tenant's jobs, most of them about no
// one entity: its reader works for every entity.
func (s *Service) ListFailedJobs(ctx context.Context, _ *connect.Request[corev1.ListFailedJobsRequest]) (*connect.Response[corev1.ListFailedJobsResponse], error) {
	if err := entitled(ctx); err != nil {
		return nil, err
	}
	out := &corev1.ListFailedJobsResponse{}
	err := s.inTx(ctx, func(tx pgx.Tx, tenantID id.ID) error {
		jobs, err := s.jobs.Failed(ctx, tx, tenantID)
		if err != nil {
			return err
		}
		for _, job := range jobs {
			var args struct {
				CalendarID   string `json:"calendar_id"`
				BusinessDate string `json:"business_date"`
				AccountID    string `json:"account_id"`
			}
			if err := json.Unmarshal(job.Args, &args); err != nil {
				return err
			}
			if accountID, err := id.Parse(args.AccountID); err == nil {
				if err := s.read(ctx, tx, tenantID, "ListFailedJobs", accountID); err != nil {
					return err
				}
			}
			out.Jobs = append(out.Jobs, &corev1.FailedJob{
				JobId: job.ID, Kind: job.Kind, CalendarId: args.CalendarID, BusinessDate: args.BusinessDate, AccountId: args.AccountID,
				Attempts: int32(job.Attempts), FailedAt: timestamppb.New(job.FailedAt), Error: job.Error,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

func (s *Service) RetryJob(ctx context.Context, req *connect.Request[corev1.RetryJobRequest]) (*connect.Response[corev1.RetryJobResponse], error) {
	m := req.Msg
	resp := &corev1.RetryJobResponse{}
	err := s.run(ctx, req.Header(), m.GetMeta(), "RetryJob", commandlog.Hash("RetryJob", strconv.FormatInt(m.GetJobId(), 10)), resp,
		func(tx pgx.Tx, tenantID id.ID, _ *ledgerv1.CommandMeta) (prepared, error) {
			found, err := s.jobs.Retry(ctx, tx, tenantID, m.GetJobId())
			if err == nil && !found {
				resp.RejectionReason = "job_not_found"
			}
			return prepared{rejection: resp.RejectionReason}, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// ListCalendars is the day-close status: where each calendar stands and
// when its current business date ends.
func (s *Service) ListCalendars(ctx context.Context, _ *connect.Request[corev1.ListCalendarsRequest]) (*connect.Response[corev1.ListCalendarsResponse], error) {
	out := &corev1.ListCalendarsResponse{}
	err := s.inTx(ctx, func(tx pgx.Tx, _ id.ID) error {
		calendars, err := calendar.List(ctx, tx)
		if err != nil {
			return err
		}
		for _, c := range calendars {
			closesAt, err := calendar.ClosesAt(c)
			if err != nil {
				return err
			}
			item := &corev1.Calendar{
				CalendarId: c.CalendarID.String(), CutOff: calendar.CutOff(c), Zone: c.Zone,
				CurrentBusinessDate: c.CurrentBusinessDate.Time.Format(time.DateOnly),
				ClosesAt:            timestamppb.New(closesAt), Overdue: !s.clock.Now().Before(closesAt),
			}
			for _, d := range c.Weekdays {
				item.Weekdays = append(item.Weekdays, int32(d))
			}
			if c.ClosedAt.Valid {
				item.ClosedAt = timestamppb.New(c.ClosedAt.Time)
			}
			out.Calendars = append(out.Calendars, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

func (s *Service) SetCalendarDay(ctx context.Context, req *connect.Request[corev1.SetCalendarDayRequest]) (*connect.Response[corev1.SetCalendarDayResponse], error) {
	m := req.Msg
	calendarID, err := parseID("calendar_id", m.GetCalendarId())
	if err != nil {
		return nil, err
	}
	day, err := time.Parse(time.DateOnly, m.GetDay())
	if err != nil {
		return nil, invalid("day: not a date in the form YYYY-MM-DD")
	}
	resp := &corev1.SetCalendarDayResponse{}
	hash := commandlog.Hash("SetCalendarDay", calendarID.String(), m.GetDay(), strconv.FormatBool(m.GetBusiness()))
	err = s.run(ctx, req.Header(), m.GetMeta(), "SetCalendarDay", hash, resp,
		func(tx pgx.Tx, tenantID id.ID, _ *ledgerv1.CommandMeta) (prepared, error) {
			c, found, err := calendar.Lock(ctx, tx, calendarID)
			switch {
			case err != nil:
				return prepared{}, err
			case !found:
				resp.RejectionReason = "calendar_not_found"
			case !day.After(c.CurrentBusinessDate.Time):
				// The current date is the Ledger's already; an earlier one is closed.
				resp.RejectionReason = "day_not_after_business_date"
			default:
				err = calendar.SetDay(ctx, tx, tenantID, calendarID, day, m.GetBusiness())
			}
			return prepared{rejection: resp.RejectionReason}, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}
