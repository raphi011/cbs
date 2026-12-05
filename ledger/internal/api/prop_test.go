package api_test

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"pgregory.net/rapid"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/ledger/internal/holds"
	"github.com/raphi011/cbs/ledger/internal/model"
	"github.com/raphi011/cbs/ledger/internal/store"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
)

// machine drives the real ledger and the model with the same commands.
type machine struct {
	e        *env
	tenantID id.ID
	c        client
	model    *model.Ledger
	// Ids in creation order, to draw from.
	calendars, assets, entities, accounts, holds, transactions []id.ID
	replays                                                    []func(*rapid.T) // one per command that committed
	commands                                                   int              // rows expected in commands
	keys                                                       int
	fieldDefined                                               bool
	personal                                                   int                 // rows expected in transaction_pii
	closes                                                     int                 // rows expected in day_closes
	firstRead                                                  map[string][]string // append-only table to its rows as first read
	seen                                                       map[string]int      // outcomes per command, over all runs
}

func (m *machine) meta() *ledgerv1.CommandMeta {
	m.keys++
	return &ledgerv1.CommandMeta{IdempotencyKey: fmt.Sprintf("key-%d", m.keys), Actor: "prop", IssuedAt: timestamppb.New(m.e.db.Clock.Now())}
}

func draw[T any](t *rapid.T, from []T, label string) T {
	if len(from) == 0 {
		t.Skip("nothing to draw " + label + " from")
	}
	return rapid.SampledFrom(from).Draw(t, label)
}

// oneIn is true once in n draws. IntRange would favour its bounds.
func oneIn(t *rapid.T, n int, label string) bool {
	choices := make([]bool, n)
	choices[0] = true
	return rapid.SampledFrom(choices).Draw(t, label)
}

// send runs a command that must commit, and keeps it for replay.
func send[Req any, Resp any](m *machine, t *rapid.T, fn func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error), req *Req) *Resp {
	resp := call(t, fn, req)
	m.commands++
	m.replays = append(m.replays, func(t *rapid.T) {
		if oneIn(t, 3, "another command") {
			meta := any(req).(interface{ GetMeta() *ledgerv1.CommandMeta }).GetMeta()
			if code := codeOf(m.c.CreateEntity, &ledgerv1.CreateEntityRequest{Meta: meta, Code: "replay"}); code != connect.CodeAlreadyExists {
				t.Fatalf("key of a %T used for another command: code %v, want already_exists", req, code)
			}
			return
		}
		if again := call(t, fn, req); !proto.Equal(any(again).(proto.Message), any(resp).(proto.Message)) {
			t.Fatalf("replay of %T: got %v, first response was %v", req, again, resp)
		}
	})
	return resp
}

// outcome compares the rejection reason with the model's and counts it.
func (m *machine) outcome(t *rapid.T, command, got, want string) {
	if got != want {
		t.Fatalf("%s: rejection reason %q, model says %q", command, got, want)
	}
	if got == "" {
		got = "accepted"
	}
	m.seen[command+" "+got]++
}

// anAccount is one of the accounts, or now and then an id that is none.
func (m *machine) anAccount(t *rapid.T, label string) id.ID {
	if oneIn(t, 12, "unknown "+label) {
		return id.New(m.e.db.Clock)
	}
	return m.account(t, label)
}

// account is one of the accounts, mostly an open one: the closed ones pile
// up and reject everything alike.
func (m *machine) account(t *rapid.T, label string) id.ID {
	var open []id.ID
	for _, accountID := range m.accounts {
		if m.model.Accounts[accountID].Open {
			open = append(open, accountID)
		}
	}
	if len(open) == 0 || oneIn(t, 10, "any "+label) {
		open = m.accounts
	}
	return draw(t, open, label)
}

func (m *machine) createCalendar(t *rapid.T) {
	date := rapid.SampledFrom([]string{"2026-01-15", "2026-01-16", "2025-12-31"}).Draw(t, "business date")
	resp := send(m, t, m.c.CreateCalendar, &ledgerv1.CreateCalendarRequest{Meta: m.meta(), CurrentBusinessDate: date})
	calendarID := mustID(t, resp.CalendarId)
	m.calendars = append(m.calendars, calendarID)
	m.model.Calendars[calendarID] = date
}

func (m *machine) createEntity(t *rapid.T) {
	resp := send(m, t, m.c.CreateEntity, &ledgerv1.CreateEntityRequest{Meta: m.meta(), Code: fmt.Sprintf("E%d", len(m.entities))})
	entityID := mustID(t, resp.EntityId)
	m.entities = append(m.entities, entityID)
	m.model.Entities[entityID] = true
}

func (m *machine) createAsset(t *rapid.T) {
	calendarID := draw(t, m.calendars, "calendar")
	resp := send(m, t, m.c.CreateAsset, &ledgerv1.CreateAssetRequest{
		Meta: m.meta(), Code: fmt.Sprintf("A%d", len(m.assets)), Class: ledgerv1.AssetClass_ASSET_CLASS_FIAT,
		Scale:      rapid.Int32Range(0, 18).Draw(t, "scale"),
		CalendarId: calendarID.String(),
	})
	assetID := mustID(t, resp.AssetId)
	m.assets = append(m.assets, assetID)
	m.model.Assets[assetID] = &model.Asset{CalendarID: calendarID, Active: true}
}

func (m *machine) setAssetStatus(t *rapid.T) {
	assetID := draw(t, m.assets, "asset")
	active := rapid.Bool().Draw(t, "active")
	status := ledgerv1.AssetStatus_ASSET_STATUS_DELISTED
	if active {
		status = ledgerv1.AssetStatus_ASSET_STATUS_ACTIVE
	}
	send(m, t, m.c.SetAssetStatus, &ledgerv1.SetAssetStatusRequest{Meta: m.meta(), AssetId: assetID.String(), Status: status})
	m.model.Assets[assetID].Active = active
}

func (m *machine) defineField(t *rapid.T) {
	if m.fieldDefined {
		t.Skip("field is defined")
	}
	send(m, t, m.c.DefineMetadataField, &ledgerv1.DefineMetadataFieldRequest{
		Meta: m.meta(), Field: "purpose", Type: ledgerv1.MetadataType_METADATA_TYPE_STRING,
		Classification: ledgerv1.Classification_CLASSIFICATION_NON_PERSONAL,
	})
	send(m, t, m.c.DefineMetadataField, &ledgerv1.DefineMetadataFieldRequest{
		Meta: m.meta(), Field: "payer", Type: ledgerv1.MetadataType_METADATA_TYPE_STRING,
		Classification: ledgerv1.Classification_CLASSIFICATION_PERSONAL,
	})
	m.fieldDefined = true
}

// closeDay closes the current date of a calendar, or now and then another
// date or an unknown calendar.
func (m *machine) closeDay(t *rapid.T) {
	calendarID := draw(t, m.calendars, "calendar")
	if oneIn(t, 10, "unknown calendar") {
		calendarID = id.New(m.e.db.Clock)
	}
	date := m.model.Calendars[calendarID]
	if date == "" || oneIn(t, 6, "another date") {
		date = "2026-01-10"
	}
	day, _ := time.Parse(time.DateOnly, date)
	next := day.AddDate(0, 0, rapid.SampledFrom([]int{1, 1, 3}).Draw(t, "days")).Format(time.DateOnly)
	want := m.model.CloseDay(calendarID, date, next)
	resp := send(m, t, m.c.CloseDay, &ledgerv1.CloseDayRequest{
		Meta: m.meta(), CalendarId: calendarID.String(), BusinessDate: date, NextBusinessDate: next,
	})
	m.outcome(t, "CloseDay", resp.RejectionReason, want)
	current := "" // a rejection carries nothing else
	if want == "" {
		m.closes++
		current = next
	}
	if resp.CurrentBusinessDate != current {
		t.Fatalf("CloseDay to %s: response %v", next, resp)
	}
}

func (m *machine) openAccount(t *rapid.T) {
	entityID, assetID := draw(t, m.entities, "entity"), draw(t, m.assets, "asset")
	side := rapid.SampledFrom([]string{"C", "D"}).Draw(t, "normal side")
	req := &ledgerv1.OpenAccountRequest{
		Meta: m.meta(), EntityId: entityID.String(), AssetId: assetID.String(), Checked: rapid.Bool().Draw(t, "checked"),
		NormalSide: map[string]ledgerv1.Direction{"C": ledgerv1.Direction_DIRECTION_CREDIT, "D": ledgerv1.Direction_DIRECTION_DEBIT}[side],
	}
	if !m.model.CanOpenAccount(entityID, assetID) {
		if code := codeOf(m.c.OpenAccount, req); code != connect.CodeFailedPrecondition {
			t.Fatalf("OpenAccount on a delisted asset: code %v, want failed_precondition", code)
		}
		return
	}
	accountID := mustID(t, send(m, t, m.c.OpenAccount, req).AccountId)
	m.accounts = append(m.accounts, accountID)
	m.model.OpenAccount(accountID, entityID, assetID, side, req.Checked)
}

// openHolds are the open holds of an account, in creation order.
func (m *machine) openHolds(accountID id.ID) (out []id.ID) {
	for _, holdID := range m.holds {
		if h := m.model.Holds[holdID]; h.Open && h.AccountID == accountID {
			out = append(out, holdID)
		}
	}
	return out
}

func (m *machine) allOpenHolds() (out []id.ID) {
	for _, holdID := range m.holds {
		if m.model.Holds[holdID].Open {
			out = append(out, holdID)
		}
	}
	return out
}

func (m *machine) setConstraints(t *rapid.T) {
	accountID := m.anAccount(t, "account")
	c := model.Constraints{
		BlockDebits:  oneIn(t, 8, "block debits"),
		BlockCredits: oneIn(t, 8, "block credits"),
		Allowlist:    rapid.SampledFrom([][]string{nil, nil, nil, nil, nil, nil, {"TRANSFER", "FEE"}, {"TRANSFER"}, {}}).Draw(t, "allow-list"),
		CreditLimit:  money.FromInt64(rapid.SampledFrom([]int64{0, 0, 0, 20, 50, 100}).Draw(t, "credit limit")),
	}
	req := &ledgerv1.SetAccountConstraintsRequest{
		Meta: m.meta(), AccountId: accountID.String(), BlockDebits: c.BlockDebits, BlockCredits: c.BlockCredits,
		CreditLimit: c.CreditLimit.String(),
	}
	if c.Allowlist != nil {
		req.TypeCodeAllowlist = &ledgerv1.TypeCodeAllowlist{TypeCodes: c.Allowlist}
	}
	// Mostly with a sweep hold if the account has an open hold. Constraints
	// are replaced as a whole, so a flag set rarely would never live to see a credit.
	if !oneIn(t, 4, "without sweep hold") {
		candidates := m.openHolds(accountID)
		if oneIn(t, 8, "any hold") {
			candidates = m.holds
		}
		if len(candidates) > 0 {
			holdID := rapid.SampledFrom(candidates).Draw(t, "sweep hold")
			c.SweepHoldID, req.SweepHoldId = &holdID, holdID.String()
		}
	}
	// The sweep hold opened or released with the constraints.
	openKind := ""
	if c.SweepHoldID == nil && oneIn(t, 4, "open sweep hold") {
		openKind = "seizure"
		req.OpenSweepHold = &ledgerv1.NewSweepHold{Kind: ledgerv1.HoldKind_HOLD_KIND_SEIZURE}
	} else if oneIn(t, 4, "release sweep hold") {
		req.ReleaseSweepHold = true
	}
	want, opened := m.model.SetConstraints(accountID, c, openKind, req.ReleaseSweepHold)
	resp := send(m, t, m.c.SetAccountConstraints, req)
	m.outcome(t, "SetAccountConstraints", resp.RejectionReason, want)
	if want == "" {
		if opened != nil {
			holdID := mustID(t, resp.SweepHold.GetHoldId())
			m.model.Register(holdID, opened)
			m.model.Swept(accountID, holdID)
			m.holds = append(m.holds, holdID)
			m.wantHold(t, resp.SweepHold, resp.Balance, opened)
		}
		m.wantBalance(t, resp.Balance)
	}
}

// closeAccount runs one time in three: a closed account stays closed, and a
// run with most accounts closed tests little else.
func (m *machine) closeAccount(t *rapid.T) {
	if !oneIn(t, 3, "close") {
		t.Skip("not this time")
	}
	accountID := m.anAccount(t, "account")
	want := m.model.CloseAccount(accountID)
	resp := send(m, t, m.c.CloseAccount, &ledgerv1.CloseAccountRequest{Meta: m.meta(), AccountId: accountID.String()})
	m.outcome(t, "CloseAccount", resp.RejectionReason, want)
}

// wantBalance compares a balance in a response with the model.
func (m *machine) wantBalance(t *rapid.T, got *ledgerv1.Balance) {
	accountID := mustID(t, got.AccountId)
	a := m.model.Accounts[accountID]
	pendingDebit, reserved, pendingCredit := m.model.Held(accountID)
	if got.Booked != a.Booked.String() || got.PendingDebit != pendingDebit.String() || got.Reserved != reserved.String() ||
		got.PendingCredit != pendingCredit.String() ||
		got.CreditLimit != a.CreditLimit.String() || got.Available != m.model.Available(accountID).String() ||
		got.LastSeq != int64(len(a.Postings)) {
		t.Fatalf("balance in the response: got %v, model booked %s pending %s reserved %s limit %s with %d postings",
			got, a.Booked, pendingDebit, reserved, a.CreditLimit, len(a.Postings))
	}
}

// wantHold compares a hold and its account's balance in a response with the model.
func (m *machine) wantHold(t *rapid.T, got *ledgerv1.Hold, balance *ledgerv1.Balance, want *model.Hold) {
	if got.HoldId != want.ID.String() || got.AccountId != want.AccountID.String() || got.Amount != want.Amount.String() ||
		got.Open != want.Open || !strings.EqualFold(got.Kind.String(), "HOLD_KIND_"+want.Kind) ||
		(got.ExpiresAt == nil) != (want.ExpiresAt == nil) || (want.ExpiresAt != nil && !got.ExpiresAt.AsTime().Equal(*want.ExpiresAt)) {
		t.Fatalf("hold in the response: got %v, model %+v", got, want)
	}
	if balance != nil {
		m.wantBalance(t, balance)
	}
}

var holdKinds = map[string]ledgerv1.HoldKind{
	"authorisation": ledgerv1.HoldKind_HOLD_KIND_AUTHORISATION, "earmark": ledgerv1.HoldKind_HOLD_KIND_EARMARK,
	"seizure": ledgerv1.HoldKind_HOLD_KIND_SEIZURE, "collateral": ledgerv1.HoldKind_HOLD_KIND_COLLATERAL,
	"incoming": ledgerv1.HoldKind_HOLD_KIND_INCOMING,
}

// floor is now and then a floor for available.
func floor(t *rapid.T) (money.Amount, string) {
	if !oneIn(t, 5, "with floor") {
		return money.Amount{}, ""
	}
	v := money.FromInt64(rapid.SampledFrom([]int64{0, 5, 20, 50}).Draw(t, "min available"))
	return v, v.String()
}

func (m *machine) createHold(t *rapid.T) {
	accountID := m.anAccount(t, "account")
	kind := rapid.SampledFrom([]string{"authorisation", "authorisation", "earmark", "seizure", "collateral", "incoming", "incoming"}).Draw(t, "kind")
	amount := money.FromInt64(rapid.SampledFrom([]int64{0, 0, 1, 5, 10, 20, 40, 80}).Draw(t, "amount"))
	minAvailable, floorText := floor(t)
	req := &ledgerv1.CreateHoldRequest{
		Meta: m.meta(), AccountId: accountID.String(), Kind: holdKinds[kind], Amount: amount.String(), MinAvailable: floorText,
		Reason: "prop", ExternalRef: "ref",
	}
	var expiresAt *time.Time
	if kind == "authorisation" && rapid.Bool().Draw(t, "expires") {
		at := m.e.db.Clock.Now().Add(rapid.SampledFrom([]time.Duration{-time.Second, 30 * time.Second, 5 * time.Minute}).Draw(t, "expires in"))
		expiresAt, req.ExpiresAt = &at, timestamppb.New(at)
	}
	want, hold := m.model.CreateHold(accountID, kind, amount, minAvailable, expiresAt)
	resp := send(m, t, m.c.CreateHold, req)
	m.outcome(t, "CreateHold", resp.RejectionReason, want)
	if want != "" {
		return
	}
	holdID := mustID(t, resp.Hold.HoldId)
	m.model.Register(holdID, hold)
	m.holds = append(m.holds, holdID)
	m.wantHold(t, resp.Hold, resp.Balance, hold)
	if resp.Hold.Reason != "prop" || resp.Hold.ExternalRef != "ref" || resp.Hold.Rank != nil {
		t.Fatalf("hold in the response: %v", resp.Hold)
	}
}

// aHold is a hold, open or not, and the account to name with it: its own, or
// now and then another.
func (m *machine) aHold(t *rapid.T) (accountID, holdID id.ID) {
	// Mostly an open one: the closed ones pile up and are all alike.
	from := m.allOpenHolds()
	if oneIn(t, 6, "any hold") {
		from = m.holds
	}
	holdID = draw(t, from, "hold")
	accountID = m.model.Holds[holdID].AccountID
	if oneIn(t, 8, "another account") {
		accountID = id.New(m.e.db.Clock)
		if rapid.Bool().Draw(t, "known") {
			accountID = m.account(t, "account")
		}
	}
	return accountID, holdID
}

func (m *machine) adjustHold(t *rapid.T) {
	accountID, holdID := m.aHold(t)
	amount := money.FromInt64(rapid.SampledFrom([]int64{0, 1, 5, 10, 20, 40, 80}).Draw(t, "amount"))
	minAvailable, floorText := floor(t)
	want := m.model.AdjustHold(accountID, holdID, amount, minAvailable)
	resp := send(m, t, m.c.AdjustHold, &ledgerv1.AdjustHoldRequest{
		Meta: m.meta(), AccountId: accountID.String(), HoldId: holdID.String(), Amount: amount.String(), MinAvailable: floorText,
	})
	m.outcome(t, "AdjustHold", resp.RejectionReason, want)
	if want == "" {
		m.wantHold(t, resp.Hold, resp.Balance, m.model.Holds[holdID])
	}
}

func (m *machine) releaseHold(t *rapid.T) {
	accountID, holdID := m.aHold(t)
	want := m.model.ReleaseHold(accountID, holdID)
	resp := send(m, t, m.c.ReleaseHold, &ledgerv1.ReleaseHoldRequest{Meta: m.meta(), AccountId: accountID.String(), HoldId: holdID.String()})
	m.outcome(t, "ReleaseHold", resp.RejectionReason, want)
	if want == "" {
		m.wantHold(t, resp.Hold, resp.Balance, m.model.Holds[holdID])
	}
}

// expire moves the clock and runs one pass of the expiry worker.
func (m *machine) expire(t *rapid.T) {
	m.e.db.Clock.Advance(rapid.SampledFrom([]time.Duration{time.Second, time.Minute, 10 * time.Minute}).Draw(t, "advance"))
	if _, err := holds.ExpireDue(ctx, m.e.router, m.e.db.Clock); err != nil {
		t.Fatalf("expiry pass: %v", err)
	}
	open := len(m.allOpenHolds())
	m.model.Expire(m.e.db.Clock.Now())
	m.seen["expiry ended a hold"] += open - len(m.allOpenHolds())
}

// counterparts are the accounts in the entity and asset of an account.
func (m *machine) counterparts(of id.ID) (out []id.ID) {
	for _, accountID := range m.accounts {
		if a, o := m.model.Accounts[accountID], m.model.Accounts[of]; a.EntityID == o.EntityID && a.AssetID == o.AssetID {
			out = append(out, accountID)
		}
	}
	return out
}

func leg(p model.PostingInput) *ledgerv1.PostingInput {
	out := &ledgerv1.PostingInput{
		AccountId: p.AccountID.String(), EntityId: p.EntityID.String(), AssetId: p.AssetID.String(),
		Direction: ledgerv1.Direction_DIRECTION_CREDIT, Amount: p.Amount.String(), ValueDate: p.ValueDate,
	}
	if p.Direction == "D" {
		out.Direction = ledgerv1.Direction_DIRECTION_DEBIT
		if !p.MinAvailable.IsZero() {
			out.MinAvailable = p.MinAvailable.String()
		}
	}
	return out
}

// post sends 1 to 3 debit and credit pairs inside one entity and asset with
// equal amounts. Some transactions carry one fault.
func (m *machine) post(t *rapid.T) {
	req := &ledgerv1.PostTransactionRequest{
		Meta: m.meta(), TypeCode: rapid.SampledFrom([]string{"TRANSFER", "FEE"}).Draw(t, "type code"),
	}
	if m.fieldDefined && rapid.Bool().Draw(t, "with metadata") {
		req.Metadata = map[string]string{"purpose": rapid.String().Filter(func(s string) bool { return !strings.Contains(s, "\x00") }).Draw(t, "purpose")}
		if rapid.Bool().Draw(t, "with a personal field") {
			req.Metadata["payer"] = rapid.SampledFrom([]string{"", "Ada Lovelace", "ada@example.com"}).Draw(t, "payer")
		}
	}
	pairs := rapid.SampledFrom([]int{1, 1, 1, 2, 3}).Draw(t, "pairs")
	// Three in four transactions have no fault.
	fault := rapid.SampledFrom([]string{
		"", "", "", "", "", "", "", "", "", "", "", "", "", "", "",
		"unknown account", "another entity", "another asset", "unequal credit", "any counterpart",
	}).Draw(t, "fault")
	faulty := rapid.IntRange(0, 2*pairs-1).Draw(t, "faulty posting")

	var in []model.PostingInput
	add := func(accountID id.ID, direction string, amount int64) {
		a := m.model.Accounts[accountID]
		p := model.PostingInput{
			AccountID: accountID, EntityID: a.EntityID, AssetID: a.AssetID, Direction: direction, Amount: money.FromInt64(amount),
		}
		if len(in) == faulty {
			switch fault {
			case "unknown account":
				p.AccountID = id.New(m.e.db.Clock)
			case "another entity":
				p.EntityID = draw(t, m.entities, "entity")
			case "another asset":
				p.AssetID = draw(t, m.assets, "asset")
			case "unequal credit":
				p.Amount = money.FromInt64(amount + 1)
			}
		}
		if rapid.Bool().Draw(t, "with value date") {
			p.ValueDate = "2026-02-01"
		}
		if direction == "D" && oneIn(t, 5, "with floor") {
			p.MinAvailable = money.FromInt64(rapid.SampledFrom([]int64{5, 20, 50}).Draw(t, "min available"))
		}
		req.Postings = append(req.Postings, leg(p))
		in = append(in, p)
	}
	for range pairs {
		debit := m.account(t, "debit account")
		counterparts := m.accounts
		if fault != "any counterpart" {
			counterparts = m.counterparts(debit)
		}
		amount := rapid.Int64Range(1, 100).Draw(t, "amount")
		add(debit, "D", amount)
		add(draw(t, counterparts, "credit account"), "C", amount)
	}

	want, booked := m.model.Post(req.TypeCode, in, false, nil)
	resp := send(m, t, m.c.PostTransaction, req)
	m.outcome(t, "PostTransaction", resp.RejectionReason, want)
	if _, ok := req.Metadata["payer"]; ok && want == "" {
		m.personal++
	}
	m.wantBooked(t, resp.TransactionId, resp.Postings, resp.Balances, booked)
}

// wantBooked compares the transaction in a response with the model's and
// registers it under the real id.
func (m *machine) wantBooked(t *rapid.T, transactionID string, postings []*ledgerv1.Posting, balances []*ledgerv1.Balance, booked *model.Transaction) {
	if booked == nil {
		if transactionID != "" || len(postings) != 0 || len(balances) != 0 {
			t.Fatalf("rejected response carries transaction %s with %d postings", transactionID, len(postings))
		}
		return
	}
	if len(postings) != len(booked.Postings) {
		t.Fatalf("response has %d postings, model %d", len(postings), len(booked.Postings))
	}
	for i, want := range booked.Postings {
		got := postings[i]
		direction := "C"
		if got.Direction == ledgerv1.Direction_DIRECTION_DEBIT {
			direction = "D"
		}
		if got.AccountId != want.AccountID.String() || got.Seq != want.Seq || got.EntityId != want.EntityID.String() ||
			got.AssetId != want.AssetID.String() || direction != want.Direction || got.Amount != want.Amount.String() ||
			got.BalanceAfter != want.BalanceAfter.String() || got.BusinessDate != want.BusinessDate ||
			got.ValueDate != want.ValueDate || got.TransactionId != transactionID {
			t.Fatalf("posting %d of the response: got %v, model %+v", i, got, want)
		}
	}
	accounts := map[string]bool{}
	for _, p := range booked.Postings {
		accounts[p.AccountID.String()] = true
	}
	if len(balances) != len(accounts) {
		t.Fatalf("response has %d balances for %d accounts", len(balances), len(accounts))
	}
	for _, got := range balances {
		m.wantBalance(t, got)
	}
	id := mustID(t, transactionID)
	m.model.Transactions[id] = booked
	m.transactions = append(m.transactions, id)
	for _, h := range m.model.Holds {
		if last := h.Events[len(h.Events)-1]; last.Transaction == booked && last.Event == "adjusted" {
			m.seen["sweep raised a hold"]++
		}
	}
}

// captureHold debits the held account and credits a counterpart, mostly by
// an amount the hold covers.
func (m *machine) captureHold(t *rapid.T) {
	accountID, holdID := m.aHold(t)
	hold := m.model.Holds[holdID]
	amount := rapid.SampledFrom([]int64{1, 5, 10, 20, 40}).Draw(t, "amount")
	held := hold.Amount.BigInt().Int64()
	if held == 0 && hold.Open && !oneIn(t, 4, "capture from nothing") {
		t.Skip("the hold is empty")
	}
	if held > 0 && !oneIn(t, 6, "any amount") {
		amount = rapid.SampledFrom([]int64{1, (held + 1) / 2, held, held}).Draw(t, "amount of the hold")
	}
	a := m.model.Accounts[accountID]
	if a == nil { // an unknown account: borrow the hold's entity and asset
		a = m.model.Accounts[hold.AccountID]
	}
	candidates := m.accounts
	if m.model.Accounts[accountID] != nil && !oneIn(t, 10, "any counterpart") {
		candidates = m.counterparts(accountID) // the held account is one of them
	}
	credit := draw(t, candidates, "credit account")
	c := m.model.Accounts[credit]
	// The held account is debited, or credited from the other one if the
	// hold is an incoming one.
	own, other := "D", "C"
	if hold.Kind == "incoming" {
		own, other = "C", "D"
	}
	in := []model.PostingInput{
		{AccountID: accountID, EntityID: a.EntityID, AssetID: a.AssetID, Direction: own, Amount: money.FromInt64(amount)},
		{AccountID: credit, EntityID: c.EntityID, AssetID: c.AssetID, Direction: other, Amount: money.FromInt64(amount)},
	}
	capture := &model.Capture{AccountID: accountID, HoldID: holdID, Amount: money.FromInt64(amount), Release: rapid.Bool().Draw(t, "release")}
	req := &ledgerv1.CaptureHoldRequest{
		Meta: m.meta(), AccountId: accountID.String(), HoldId: holdID.String(), Amount: capture.Amount.String(),
		Remainder: ledgerv1.Remainder_REMAINDER_KEEP, TypeCode: rapid.SampledFrom([]string{"TRANSFER", "FEE"}).Draw(t, "type code"),
		Postings: []*ledgerv1.PostingInput{leg(in[0]), leg(in[1])},
	}
	if capture.Release {
		req.Remainder = ledgerv1.Remainder_REMAINDER_RELEASE
	}
	want, booked := m.model.Post(req.TypeCode, in, false, capture)
	resp := send(m, t, m.c.CaptureHold, req)
	m.outcome(t, "CaptureHold", resp.RejectionReason, want)
	m.wantBooked(t, resp.TransactionId, resp.Postings, resp.Balances, booked)
	if want == "" {
		m.wantHold(t, resp.Hold, nil, hold)
	}
}

func (m *machine) reverse(t *rapid.T) {
	transactionID := id.New(m.e.db.Clock)
	if !oneIn(t, 12, "unknown transaction") {
		transactionID = draw(t, m.transactions, "transaction")
	}
	force := oneIn(t, 3, "force")
	req := &ledgerv1.ReverseTransactionRequest{Meta: m.meta(), TransactionId: transactionID.String(), Overdraw: ledgerv1.Overdraw_OVERDRAW_REJECT}
	if force {
		req.Overdraw = ledgerv1.Overdraw_OVERDRAW_FORCE
	}
	want, booked := m.model.Reverse(transactionID, force)
	resp := send(m, t, m.c.ReverseTransaction, req)
	m.outcome(t, "ReverseTransaction", resp.RejectionReason, want)
	m.wantBooked(t, resp.TransactionId, resp.Postings, resp.Balances, booked)
}

// replay resends an earlier command: unchanged it returns the first
// response, under another command it is an error. Neither changes the ledger.
func (m *machine) replay(t *rapid.T) {
	draw(t, m.replays, "earlier command")(t)
}

func sameID(a, b *id.ID) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// check compares the database with the model, row by row, and runs the
// integrity checks (P2, hashes, gapless seq).
func (m *machine) check(t *rapid.T) {
	m.e.inTx(t, m.tenantID, func(tx pgx.Tx) {
		balances := query[store.Balance](t, tx, "SELECT * FROM balances")
		if len(balances) != len(m.model.Accounts) {
			t.Fatalf("%d balances, model has %d accounts", len(balances), len(m.model.Accounts))
		}
		for _, b := range balances {
			a := m.model.Accounts[b.AccountID]
			pendingDebit, reserved, pendingCredit := m.model.Held(b.AccountID)
			if !b.Booked.Equal(a.Booked) || !b.CreditLimit.Equal(a.CreditLimit) || !b.PendingDebit.Equal(pendingDebit) ||
				!b.Reserved.Equal(reserved) || !b.PendingCredit.Equal(pendingCredit) || b.LastSeq != int64(len(a.Postings)) {
				t.Fatalf("balance %+v, model booked %s limit %s pending %s reserved %s with %d postings",
					b, a.Booked, a.CreditLimit, pendingDebit, reserved, len(a.Postings))
			}
		}
		for _, got := range query[store.Account](t, tx, "SELECT * FROM accounts") {
			a := m.model.Accounts[got.AccountID]
			if (got.Status == "open") != a.Open || got.BlockDebits != a.BlockDebits || got.BlockCredits != a.BlockCredits ||
				(got.TypeCodeAllowlist == nil) != (a.Allowlist == nil) || !slices.Equal(got.TypeCodeAllowlist, a.Allowlist) ||
				!sameID(got.SweepHoldID, a.SweepHoldID) || got.Checked != a.Checked || got.NormalSide != a.NormalSide {
				t.Fatalf("account %+v, model %+v", got, a)
			}
		}
		postings := query[store.Posting](t, tx, "SELECT * FROM postings")
		total := 0
		for _, a := range m.model.Accounts {
			total += len(a.Postings)
		}
		if len(postings) != total {
			t.Fatalf("%d postings, model has %d", len(postings), total)
		}
		for _, p := range postings {
			want := m.model.Accounts[p.AccountID].Postings[p.Seq-1]
			if p.TenantID != m.tenantID || p.EntityID != want.EntityID || p.AssetID != want.AssetID || p.Direction != want.Direction ||
				!p.Amount.Equal(want.Amount) || !p.BalanceAfter.Equal(want.BalanceAfter) ||
				p.BusinessDate.Time.Format("2006-01-02") != want.BusinessDate || p.ValueDate.Time.Format("2006-01-02") != want.ValueDate {
				t.Fatalf("posting %+v, model %+v", p, want)
			}
		}

		transactions := query[store.Transaction](t, tx, "SELECT * FROM transactions")
		if len(transactions) != len(m.model.Transactions) {
			t.Fatalf("%d transactions, model has %d", len(transactions), len(m.model.Transactions))
		}
		reversed := map[id.ID]bool{}
		idOf := map[*model.Transaction]id.ID{}
		for _, got := range transactions {
			want := m.model.Transactions[got.TransactionID]
			if want == nil || got.TypeCode != want.TypeCode {
				t.Fatalf("transaction %+v, model %+v", got, want)
			}
			idOf[want] = got.TransactionID
			if got.ReversesTransactionID != nil {
				if reversed[*got.ReversesTransactionID] {
					t.Fatalf("transaction %s is reversed twice", *got.ReversesTransactionID)
				}
				reversed[*got.ReversesTransactionID] = true
			}
		}
		for transactionID, want := range m.model.Transactions {
			if reversed[transactionID] != want.Reversed {
				t.Fatalf("transaction %s: reversed %t, model %t", transactionID, reversed[transactionID], want.Reversed)
			}
		}

		// Holds: the open rows, and the whole event stream of every hold.
		open := query[store.OpenHold](t, tx, "SELECT * FROM open_holds")
		for _, got := range open {
			want := m.model.Holds[got.HoldID]
			if want == nil || !want.Open || got.AccountID != want.AccountID || got.HoldKind != want.Kind || !got.Amount.Equal(want.Amount) ||
				got.ExpiresAt.Valid != (want.ExpiresAt != nil) || (want.ExpiresAt != nil && !got.ExpiresAt.Time.Equal(*want.ExpiresAt)) {
				t.Fatalf("open hold %+v, model %+v", got, want)
			}
		}
		events := map[id.ID][]store.HoldEvent{}
		for _, ev := range query[store.HoldEvent](t, tx, "SELECT * FROM hold_events ORDER BY hold_id, event_seq") {
			events[ev.HoldID] = append(events[ev.HoldID], ev)
		}
		wantOpen := 0
		for holdID, want := range m.model.Holds {
			if want.Open {
				wantOpen++
			}
			got := events[holdID]
			if len(got) != len(want.Events) {
				t.Fatalf("hold %s: %d events, model %d", holdID, len(got), len(want.Events))
			}
			a := m.model.Accounts[want.AccountID]
			for i, ev := range want.Events {
				var transactionID *id.ID
				if ev.Transaction != nil {
					v := idOf[ev.Transaction]
					transactionID = &v
				}
				if g := got[i]; g.Event != ev.Event || !g.AmountAfter.Equal(ev.AmountAfter) || !sameID(g.TransactionID, transactionID) ||
					g.AccountID != want.AccountID || g.EntityID != a.EntityID || g.AssetID != a.AssetID || g.HoldKind != want.Kind {
					t.Fatalf("hold %s, event %d: %+v, model %+v", holdID, i+1, g, ev)
				}
			}
		}
		if len(open) != wantOpen || len(events) != len(m.model.Holds) {
			t.Fatalf("%d open holds and %d holds with events, model has %d and %d", len(open), len(events), wantOpen, len(m.model.Holds))
		}

		calendars := query[store.Calendar](t, tx, "SELECT * FROM calendars")
		if len(calendars) != len(m.model.Calendars) {
			t.Fatalf("%d calendars, model has %d", len(calendars), len(m.model.Calendars))
		}
		for _, got := range calendars {
			if want := m.model.Calendars[got.CalendarID]; got.CurrentBusinessDate.Time.Format(time.DateOnly) != want {
				t.Fatalf("calendar %s is at %s, model at %s", got.CalendarID, got.CurrentBusinessDate.Time.Format(time.DateOnly), want)
			}
		}
		if got := count(t, tx, "day_closes"); got != m.closes {
			t.Fatalf("%d day closes, want %d", got, m.closes)
		}
		if got := count(t, tx, "transaction_pii"); got != m.personal {
			t.Fatalf("%d personal fields, want %d", got, m.personal)
		}
		if got := count(t, tx, "commands"); got != m.commands {
			t.Fatalf("%d commands, want %d", got, m.commands)
		}
		// P3: every row of an append-only table is still what it was when
		// it was first read.
		for _, table := range []string{"day_closes", "commands", "transactions", "postings", "transaction_pii", "hold_events", "chain_roots"} {
			type row struct{ Row string }
			now := map[string]bool{}
			var rows []string
			for _, r := range query[row](t, tx, "SELECT to_jsonb(t)::text AS row FROM "+table+" t") {
				now[r.Row] = true
				rows = append(rows, r.Row)
			}
			for _, first := range m.firstRead[table] {
				if !now[first] {
					t.Fatalf("%s: a row changed or is gone since it was first read: %s", table, first)
				}
			}
			m.firstRead[table] = rows
		}
		checkIntegrity(t, tx)
	})
}

// P1, with P2 and a recomputation of every hash after every step.
func TestPropLedgerMatchesModel(t *testing.T) {
	e := newEnv(t)
	seen := map[string]int{}
	rapid.Check(t, func(rt *rapid.T) {
		m := &machine{e: e, tenantID: e.db.NewTenant(t), model: model.New(), seen: seen, firstRead: map[string][]string{}}
		m.c = e.client(m.tenantID)
		// Start with one book that has accounts, so most runs move money.
		m.createCalendar(rt)
		m.createEntity(rt)
		m.createAsset(rt)
		for range 3 {
			m.openAccount(rt)
		}
		rt.Repeat(map[string]func(*rapid.T){
			"":               m.check,
			"createCalendar": m.createCalendar,
			"createEntity":   m.createEntity,
			"createAsset":    m.createAsset,
			"setAssetStatus": m.setAssetStatus,
			"defineField":    m.defineField,
			"openAccount":    m.openAccount,
			"setConstraints": m.setConstraints, "setConstraints 2": m.setConstraints,
			"closeAccount": m.closeAccount,
			"closeDay":     m.closeDay, "closeDay 2": m.closeDay,
			// Repeat draws each name equally often; the commands that move
			// or reserve money are listed more than once.
			"post": m.post, "post 2": m.post, "post 3": m.post, "post 4": m.post,
			"reverse": m.reverse, "reverse 2": m.reverse,
			"createHold": m.createHold, "createHold 2": m.createHold, "createHold 3": m.createHold,
			"adjustHold": m.adjustHold, "adjustHold 2": m.adjustHold,
			"captureHold": m.captureHold, "captureHold 2": m.captureHold, "captureHold 3": m.captureHold,
			"releaseHold": m.releaseHold,
			"expire":      m.expire,
			"replay":      m.replay,
		})
	})
	outcomes := make([]string, 0, len(seen))
	for outcome, n := range seen {
		outcomes = append(outcomes, fmt.Sprintf("%-55s %d", outcome, n))
	}
	sort.Strings(outcomes)
	t.Logf("outcomes over all runs:\n%s", strings.Join(outcomes, "\n"))
}
