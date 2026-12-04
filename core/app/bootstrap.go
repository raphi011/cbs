package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/core/internal/assets"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/calendar"
	"github.com/raphi011/cbs/core/internal/entities"
	"github.com/raphi011/cbs/core/internal/identifiers"
	"github.com/raphi011/cbs/core/internal/ledgerclient"
	"github.com/raphi011/cbs/core/internal/postingrules"
	"github.com/raphi011/cbs/core/internal/products"
	"github.com/raphi011/cbs/core/internal/products/currentaccount"
	"github.com/raphi011/cbs/core/internal/tenants"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
	"github.com/raphi011/cbs/platform/mtls"
	"github.com/raphi011/cbs/platform/tenant"
)

// LedgerOperations are the operations of the Ledger that Core calls: what
// the Ledger's allow-list has to grant Core's certificate.
var LedgerOperations = []string{
	"CreateCalendar", "CreateAsset", "SetAssetStatus", "CreateEntity", "OpenAccount", "SetAccountConstraints", "CloseAccount",
	"PostTransaction", "GetBalances", "ListPostings", "CloseDay", "ListHolds", "GetCommand",
}

// The template a tenant starts from. The tenant owns the data afterwards.
const (
	ProductCurrentAccount = "current_account"
	EntityMain            = entities.Main // the entity a tenant starts with
	TypeDeposit           = "DEPOSIT"     // cash in: debit cash clearing, credit the customer
	TypeWithdrawal        = "WITHDRAWAL"  // cash out: the reverse
	cashClearing          = "cash_clearing"
	adjustments           = "adjustments" // the other side of a manual adjustment
	feeIncome             = "fee_income"  // the other side of a fee
	glCash, glDeposits    = "1000", "2000"
	glAdjustments         = "2990"
	glFeeIncome           = "4000"
	// The number range of the entity MAIN: IBANs of a bank code that no
	// bank has, with an account part of 11 digits.
	ibanCountry, ibanBankCode, ibanAccountDigits = "AT", "99999", 11
)

type Bootstrap struct {
	OwnerDSN   string // core_owner: registers the tenant
	AppDSN     string // core_app: writes the reference data
	LedgerURL  string
	LedgerTLS  *mtls.Files        // as in Config
	LedgerHTTP connect.HTTPClient // nil: a client with a timeout, and with LedgerTLS
	Clock      clock.Clock        // nil: the system clock
	TenantID   id.ID              // a tenant the Ledger knows
	// When the calendar's business dates end: a time of day up to 24:00 and
	// an IANA zone. Empty: 24:00 and UTC.
	CutOff, Zone string
	// The current account's monthly fee, an integer in the asset's smallest
	// unit, and what is booked of it when the account cannot pay: overdraw,
	// partial, defer or waive. Empty: no fee, and overdraw.
	MonthlyFee, FeeInsufficientFunds string
}

// BootstrapTenant gives a tenant of the Ledger what Core needs to open and
// post to a current account: in the Ledger a calendar at today's date in
// the calendar's zone, which Core records with its cut-off, the
// asset EUR, the entity MAIN, a cash clearing account, one for manual
// adjustments and one for fee income; in Core the tenant, the asset, the
// entity with its number range, the product with its fee and the posting rules of
// deposits, withdrawals, adjustments and fees. A tenant
// that has the entity is left as it is. A run that stopped half way can be
// repeated on the same day; later the Ledger refuses the other calendar date.
func BootstrapTenant(ctx context.Context, b Bootstrap) error {
	b.Clock = cmp.Or[clock.Clock](b.Clock, clock.System{})
	b.CutOff, b.Zone = cmp.Or(b.CutOff, "24:00"), cmp.Or(b.Zone, "UTC")
	if _, err := calendar.ParseCutOff(b.CutOff); err != nil {
		return err
	}
	today, err := calendar.Today(b.Zone, b.Clock.Now())
	if err != nil {
		return err
	}
	terms := products.Terms{FeeInsufficientFunds: cmp.Or(b.FeeInsufficientFunds, currentaccount.Overdraw)}
	if terms.MonthlyFee, err = money.Parse(cmp.Or(b.MonthlyFee, "0")); err != nil || terms.MonthlyFee.Sign() < 0 {
		return fmt.Errorf("monthly fee %q: want an integer in the asset's smallest unit, not negative", b.MonthlyFee)
	}
	if !slices.Contains(currentaccount.Options, terms.FeeInsufficientFunds) {
		return fmt.Errorf("fee on insufficient funds %q: want one of %v", b.FeeInsufficientFunds, currentaccount.Options)
	}
	httpClient, err := ledgerHTTP(b.LedgerHTTP, b.LedgerTLS)
	if err != nil {
		return err
	}
	ledger := ledgerclient.New(httpClient, b.LedgerURL)
	ctx = tenant.With(ctx, b.TenantID)

	owner, err := pgx.Connect(ctx, b.OwnerDSN)
	if err != nil {
		return err
	}
	err = tenants.Create(ctx, owner, b.TenantID)
	_ = owner.Close(ctx)
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, b.AppDSN)
	if err != nil {
		return err
	}
	defer pool.Close()
	router := &tenant.Router{Default: pool}
	var done bool
	err = router.InTx(ctx, func(tx pgx.Tx) error {
		_, err := entities.ByCode(ctx, tx, entities.Main)
		done = err == nil
		if errors.Is(err, entities.ErrNotFound) {
			return nil
		}
		return err
	})
	if err != nil || done {
		return err
	}

	// Fixed keys: a repeated run gets the ids of the first one.
	meta := func(step string) *ledgerv1.CommandMeta {
		return &ledgerv1.CommandMeta{IdempotencyKey: "core-bootstrap:" + step, Actor: "core:bootstrap"}
	}
	ledgerCalendar, err := ledger.CreateCalendar(ctx, connect.NewRequest(&ledgerv1.CreateCalendarRequest{
		Meta: meta("calendar"), CurrentBusinessDate: today.Format(time.DateOnly),
	}))
	if err != nil {
		return fmt.Errorf("ledger: calendar: %w", err)
	}
	asset, err := ledger.CreateAsset(ctx, connect.NewRequest(&ledgerv1.CreateAssetRequest{
		Meta: meta("asset"), Code: "EUR", Class: ledgerv1.AssetClass_ASSET_CLASS_FIAT, Scale: 2,
		Rounding: ledgerv1.Rounding_ROUNDING_HALF_EVEN, MinUnit: "1", CalendarId: ledgerCalendar.Msg.GetCalendarId(),
	}))
	if err != nil {
		return fmt.Errorf("ledger: asset: %w", err)
	}
	entity, err := ledger.CreateEntity(ctx, connect.NewRequest(&ledgerv1.CreateEntityRequest{Meta: meta("entity"), Code: entities.Main}))
	if err != nil {
		return fmt.Errorf("ledger: entity: %w", err)
	}
	// Unchecked: an internal account has no balance constraint.
	clearing, err := ledger.OpenAccount(ctx, connect.NewRequest(&ledgerv1.OpenAccountRequest{
		Meta: meta(cashClearing), EntityId: entity.Msg.GetEntityId(), AssetId: asset.Msg.GetAssetId(),
	}))
	if err != nil {
		return fmt.Errorf("ledger: %s: %w", cashClearing, err)
	}
	adjusting, err := ledger.OpenAccount(ctx, connect.NewRequest(&ledgerv1.OpenAccountRequest{
		Meta: meta(adjustments), EntityId: entity.Msg.GetEntityId(), AssetId: asset.Msg.GetAssetId(),
	}))
	if err != nil {
		return fmt.Errorf("ledger: %s: %w", adjustments, err)
	}
	income, err := ledger.OpenAccount(ctx, connect.NewRequest(&ledgerv1.OpenAccountRequest{
		Meta: meta(feeIncome), EntityId: entity.Msg.GetEntityId(), AssetId: asset.Msg.GetAssetId(),
	}))
	if err != nil {
		return fmt.Errorf("ledger: %s: %w", feeIncome, err)
	}
	var calendarID, assetID, entityID, clearingID, adjustingID, incomeID id.ID
	for text, to := range map[string]*id.ID{
		ledgerCalendar.Msg.GetCalendarId(): &calendarID, asset.Msg.GetAssetId(): &assetID, entity.Msg.GetEntityId(): &entityID,
		clearing.Msg.GetAccountId(): &clearingID, adjusting.Msg.GetAccountId(): &adjustingID, income.Msg.GetAccountId(): &incomeID,
	} {
		if *to, err = id.Parse(text); err != nil {
			return err
		}
	}

	return router.InTx(ctx, func(tx pgx.Tx) error {
		if err := calendar.Create(ctx, tx, b.TenantID, calendarID, b.CutOff, b.Zone, today); err != nil {
			return err
		}
		terms.CalendarID = &calendarID
		if err := assets.Create(ctx, tx, b.TenantID, "EUR", assetID); err != nil {
			return err
		}
		name, country, currency, bankCode, digits := entities.Main, ibanCountry, "EUR", ibanBankCode, int32(ibanAccountDigits)
		err := entities.Create(ctx, tx, entities.Created{
			TenantID: b.TenantID, Code: entities.Main, EntityID: &entityID, Name: &name, Country: &country,
			FunctionalCurrency: &currency, BankCode: &bankCode, AccountDigits: &digits,
		})
		if err != nil {
			return err
		}
		if err := identifiers.CreateRange(ctx, tx, b.TenantID, entityID, ibanCountry, ibanBankCode, ibanAccountDigits); err != nil {
			return err
		}
		err = products.Create(ctx, tx, b.TenantID, id.New(b.Clock), ProductCurrentAccount, products.KindCurrentAccount, assetID, entityID, terms, b.Clock.Now())
		if err != nil {
			return err
		}
		for code, ledgerAccountID := range map[string]id.ID{cashClearing: clearingID, adjustments: adjustingID, feeIncome: incomeID} {
			err = postingrules.CreateInternalAccount(ctx, tx, postingrules.InternalAccount{
				TenantID: b.TenantID, Code: code, AssetID: assetID, EntityID: entityID, LedgerAccountID: ledgerAccountID,
			})
			if err != nil {
				return err
			}
		}
		for _, rule := range []postingrules.NewRule{
			{TypeCode: TypeDeposit, CustomerDirection: postingrules.Credit, InternalAccountCode: cashClearing, GlDebit: glCash, GlCredit: glDeposits},
			{TypeCode: TypeWithdrawal, CustomerDirection: postingrules.Debit, InternalAccountCode: cashClearing, GlDebit: glDeposits, GlCredit: glCash},
			{TypeCode: postingrules.AdjustmentCredit, CustomerDirection: postingrules.Credit, InternalAccountCode: adjustments, GlDebit: glAdjustments, GlCredit: glDeposits},
			{TypeCode: postingrules.AdjustmentDebit, CustomerDirection: postingrules.Debit, InternalAccountCode: adjustments, GlDebit: glDeposits, GlCredit: glAdjustments},
			{TypeCode: postingrules.Fee, CustomerDirection: postingrules.Debit, InternalAccountCode: feeIncome, GlDebit: glDeposits, GlCredit: glFeeIncome},
		} {
			rule.TenantID = b.TenantID
			if err := postingrules.CreateRule(ctx, tx, rule); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetStaffRole gives the subject of an identity provider's token a tenant
// and a role in it, maker or checker, replacing what it had. It needs
// core_owner.
func SetStaffRole(ctx context.Context, ownerDSN, subject string, tenantID id.ID, role string) error {
	owner, err := pgx.Connect(ctx, ownerDSN)
	if err != nil {
		return err
	}
	defer func() { _ = owner.Close(ctx) }()
	return authz.SetRole(ctx, owner, subject, tenantID, authz.Role(role))
}
