package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/core/internal/accounts"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/calendar"
	"github.com/raphi011/cbs/core/internal/commandlog"
	"github.com/raphi011/cbs/core/internal/fees"
	"github.com/raphi011/cbs/core/internal/intents"
	"github.com/raphi011/cbs/core/internal/outbox"
	"github.com/raphi011/cbs/core/internal/postingrules"
	"github.com/raphi011/cbs/core/internal/products"
	"github.com/raphi011/cbs/core/internal/products/currentaccount"
	"github.com/raphi011/cbs/core/internal/scheduler"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
	"github.com/raphi011/cbs/platform/tenant"
)

// feeStep is the next thing to do about an account's monthly fee.
type feeStep struct {
	row    fees.Step    // the month's row: a new one, or the one that is open
	charge money.Amount // to book now
	waive  money.Amount // to waive now, if nothing is booked
	force  bool         // book it whatever the balance
}

// nextFee finds the next step of the account's fee: an open amount of an
// earlier month that can be settled now, oldest first, or else the oldest
// month the account owes and has no fee for. A month is owed once the
// calendar's business date is past it; a closing account owes up to the day
// its closure was approved. Without available it answers whether anything
// is left to settle at all, whatever the funds.
func (s *Service) nextFee(ctx context.Context, tx pgx.Tx, tenantID id.ID, a accounts.Account, available *money.Amount) (step feeStep, due bool, err error) {
	closing := a.Status == accounts.StatusClosing
	if a.Status != accounts.StatusActive && !closing {
		return step, false, nil
	}
	terms, err := products.TermsOf(ctx, tx, a.ProductID, a.ProductVersion)
	if err != nil || terms.MonthlyFee.IsZero() {
		return step, false, err
	}
	c, err := calendar.Get(ctx, tx, terms.CalendarID)
	if err != nil {
		return step, false, err
	}
	activeFrom, closingOn, err := accounts.StatusDates(ctx, tx, a.AccountID, c.Zone)
	if err != nil || activeFrom.IsZero() {
		return step, false, err
	}
	rows, err := fees.List(ctx, tx, a.AccountID)
	if err != nil {
		return step, false, err
	}
	option := terms.FeeInsufficientFunds
	step.force = option == currentaccount.Overdraw || option == currentaccount.Defer && closing
	decide := func(due money.Amount) (charge, waive money.Amount) {
		if available == nil {
			return due, waive
		}
		return currentaccount.Collect(option, due, *available, closing)
	}
	for _, row := range rows {
		open := fees.Open(row)
		if open.Sign() <= 0 {
			continue
		}
		if step.charge, step.waive = decide(open); step.charge.Sign() > 0 || step.waive.Sign() > 0 {
			step.row = fees.Step{
				TenantID: row.TenantID, AccountID: row.AccountID, Period: row.Period, ProductVersion: row.ProductVersion,
				MonthlyFee: row.MonthlyFee, Days: row.Days, DaysInPeriod: row.DaysInPeriod,
				InsufficientFunds: row.InsufficientFunds, Amount: row.Amount, CreatedAt: row.CreatedAt,
			}
			return step, true, nil
		}
	}
	// The last day the account owes for: of the month before the business
	// date's, or of its life.
	today := c.CurrentBusinessDate.Time
	through := today.AddDate(0, 0, -today.Day())
	if closing {
		through = closingOn
	}
	period := time.Date(activeFrom.Year(), activeFrom.Month(), 1, 0, 0, 0, 0, time.UTC)
	if n := len(rows); n > 0 {
		period = rows[n-1].Period.Time.AddDate(0, 1, 0)
	}
	if period.After(through) {
		return step, false, nil
	}
	days, of := currentaccount.Days(period, activeFrom, through)
	amount := currentaccount.Fee(terms.MonthlyFee, days, of)
	step.charge, step.waive = decide(amount)
	step.row = fees.Step{
		TenantID: tenantID, AccountID: a.AccountID, Period: pgtype.Date{Time: period, Valid: true}, ProductVersion: a.ProductVersion,
		MonthlyFee: terms.MonthlyFee, Days: int32(days), DaysInPeriod: int32(of),
		InsufficientFunds: option, Amount: amount, CreatedAt: pgtype.Timestamptz{Time: s.clock.Now(), Valid: true},
	}
	return step, true, nil
}

// feeState is the fee as its events carry it.
func feeState(c fees.Charge) *eventsv1.FeeState {
	return &eventsv1.FeeState{
		Amount: c.Amount.String(), Charged: c.Charged.String(), Waived: c.Waived.String(), Open: fees.Open(c).String(),
		InsufficientFunds: c.InsufficientFunds,
	}
}

// waived writes the event of an amount of the fee that was waived.
func (s *Service) waived(ctx context.Context, tx pgx.Tx, c fees.Charge, assetID id.ID, amount money.Amount, from outbox.Origin) error {
	return s.emitAccount(ctx, tx, c.TenantID, c.AccountID, from, func(e *eventsv1.Event) {
		e.Payload = &eventsv1.Event_FeeWaived{FeeWaived: &eventsv1.FeeWaived{
			AccountId: c.AccountID.String(), Period: c.Period.Time.Format("2006-01"), Amount: amount.String(), Fee: feeState(c),
			AssetId: assetID.String(),
		}}
	})
}

func toFee(c fees.Charge) *corev1.FeeCharge {
	return &corev1.FeeCharge{
		Period: c.Period.Time.Format("2006-01"), Days: c.Days, DaysInPeriod: c.DaysInPeriod, MonthlyFee: c.MonthlyFee.String(),
		Amount: c.Amount.String(), Charged: c.Charged.String(), Waived: c.Waived.String(), Open: fees.Open(c).String(),
		InsufficientFunds: c.InsufficientFunds,
	}
}

func (s *Service) ChargeFee(ctx context.Context, req *connect.Request[corev1.ChargeFeeRequest]) (*connect.Response[corev1.ChargeFeeResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	// What the account can pay is asked before the transaction that
	// decides. If it has less by the time the Ledger books, the Ledger
	// refuses, unless the fee overdraws anyway, and the next command decides
	// again.
	var ledgerAccount string
	err = s.inTx(ctx, func(tx pgx.Tx, _ id.ID) error {
		a, err := accounts.Get(ctx, tx, accountID)
		if errors.Is(err, accounts.ErrNotFound) {
			return nil
		}
		ledgerAccount = a.LedgerAccountID.String()
		return err
	})
	if err != nil {
		return nil, err
	}
	var available money.Amount
	if ledgerAccount != "" {
		balances, err := s.ledger.GetBalances(ctx, connect.NewRequest(&ledgerv1.GetBalancesRequest{AccountIds: []string{ledgerAccount}}))
		if err != nil || len(balances.Msg.GetBalances()) != 1 {
			return nil, ledgerUnavailable(ctx, err)
		}
		if available, err = money.Parse(balances.Msg.GetBalances()[0].GetAvailable()); err != nil {
			return nil, ledgerUnavailable(ctx, err)
		}
	}
	key := m.GetMeta().GetIdempotencyKey()
	resp := &corev1.ChargeFeeResponse{}
	err = s.run(ctx, req.Header(), m.GetMeta(), "ChargeFee", commandlog.Hash("ChargeFee", accountID.String()), resp,
		func(tx pgx.Tx, tenantID id.ID, ledgerMeta *ledgerv1.CommandMeta) (prepared, error) {
			p, err := func() (p prepared, err error) {
				a, err := accounts.Lock(ctx, tx, accountID)
				switch {
				case errors.Is(err, accounts.ErrNotFound):
					return prepared{rejection: "account_not_found"}, nil
				case err != nil:
					return p, err
				case a.Status != accounts.StatusActive && a.Status != accounts.StatusClosing:
					return prepared{rejection: "account_not_active"}, nil
				}
				// One at a time: the next step is decided from what the last one booked.
				if busy, err := intents.PendingOn(ctx, tx, accountID, []string{"ChargeFee"}); err != nil {
					return p, err
				} else if busy {
					return p, connect.NewError(connect.CodeAborted,
						errors.New("an earlier fee of this account is not completed yet; repeat the command"))
				}
				step, due, err := s.nextFee(ctx, tx, tenantID, a, &available)
				if err != nil {
					return p, err
				}
				if !due {
					return prepared{rejection: "nothing_due"}, nil
				}
				if step.charge.Sign() > 0 {
					if p, err = posting(ctx, tx, a, postingrules.Fee, step.charge.String(), "", ledgerMeta); err != nil || p.rejection != "" {
						return p, err
					}
					if step.force {
						p.ledgerRequest.(*ledgerv1.PostTransactionRequest).Overdraw = ledgerv1.Overdraw_OVERDRAW_FORCE
					}
					step.row.PendingKey = &key
				} else {
					step.row.Waived = step.waive
				}
				row, err := fees.Begin(ctx, tx, step.row)
				resp.Fee = toFee(row)
				// A fee that is deferred is neither booked nor waived: no event.
				if err == nil && step.charge.Sign() <= 0 && step.waive.Sign() > 0 {
					err = s.waived(ctx, tx, row, a.AssetID, step.waive, origin(ctx, req.Header(), m.GetMeta()))
				}
				return p, err
			}()
			p.accountID, resp.RejectionReason = &accountID, p.rejection
			return p, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func applyChargeFee(ctx context.Context, s *Service, tx pgx.Tx, in intents.Intent, answer proto.Message) (proto.Message, string, error) {
	a := answer.(*ledgerv1.PostTransactionResponse)
	var booked money.Amount
	if a.GetRejectionReason() == "" {
		sent := &ledgerv1.PostTransactionRequest{}
		if err := proto.Unmarshal(in.LedgerRequest, sent); err != nil || len(sent.GetPostings()) == 0 {
			return nil, "", fmt.Errorf("intent %s: the fee's request: %w", in.IntentID, err)
		}
		var err error
		if booked, err = money.Parse(sent.GetPostings()[0].GetAmount()); err != nil {
			return nil, "", err
		}
	}
	row, err := fees.Settle(ctx, tx, *in.AccountID, in.IdempotencyKey, booked)
	if err != nil {
		return nil, "", err
	}
	if booked.Sign() > 0 {
		account, err := accounts.Get(ctx, tx, *in.AccountID)
		if err != nil {
			return nil, "", err
		}
		err = s.emitAccount(ctx, tx, in.TenantID, *in.AccountID, originOf(in), func(e *eventsv1.Event) {
			e.Payload = &eventsv1.Event_FeeCharged{FeeCharged: &eventsv1.FeeCharged{
				AccountId: in.AccountID.String(), Period: row.Period.Time.Format("2006-01"), Amount: booked.String(),
				TransactionId: a.GetTransactionId(), Fee: feeState(row),
				AssetId: account.AssetID.String(),
			}}
		})
		// The rest of a fee that is charged partially was waived with this
		// booking, and nothing of it before: a step either books or waives.
		if err == nil && row.InsufficientFunds == currentaccount.Partial && row.Waived.Sign() > 0 {
			err = s.waived(ctx, tx, row, account.AssetID, row.Waived, originOf(in))
		}
		if err != nil {
			return nil, "", err
		}
	}
	return &corev1.ChargeFeeResponse{
		RejectionReason: a.GetRejectionReason(), Fee: toFee(row), TransactionId: a.GetTransactionId(),
	}, a.GetRejectionReason(), nil
}

// Fee sends the ChargeFee command for an account the dispatch found owing.
// A refusal by the Ledger is the job's failure, for the failed-job queue;
// that nothing is due, or that an earlier fee has no outcome yet, is not.
func (s *Service) Fee(ctx context.Context, job scheduler.ChargeFee, key string) error {
	tenantID, err := id.Parse(job.TenantID)
	if err != nil {
		return err
	}
	ctx = authz.With(tenant.With(ctx, tenantID), authz.Staff{Subject: schedulerActor, TenantID: tenantID, AllEntities: true})
	resp, err := s.ChargeFee(ctx, connect.NewRequest(&corev1.ChargeFeeRequest{
		Meta: &corev1.CommandMeta{IdempotencyKey: key, IssuedAt: timestamppb.New(s.clock.Now())}, AccountId: job.AccountID,
	}))
	switch code := connect.CodeOf(err); {
	case err != nil && (code == connect.CodeUnavailable || code == connect.CodeAborted):
		// Recorded as an intent, or behind one: the recovery completes it
		// and the dispatch asks again.
		return nil
	case err != nil:
		return err
	}
	if rejection := resp.Msg.GetRejectionReason(); rejection != "" && rejection != "nothing_due" {
		return fmt.Errorf("fee of account %s: %s", job.AccountID, rejection)
	}
	return nil
}
