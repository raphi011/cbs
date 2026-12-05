package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/core/internal/api"
	"github.com/raphi011/cbs/core/internal/assets"
	"github.com/raphi011/cbs/core/internal/authz"
	"github.com/raphi011/cbs/core/internal/calendar"
	"github.com/raphi011/cbs/core/internal/entities"
	"github.com/raphi011/cbs/core/internal/identifiers"
	"github.com/raphi011/cbs/core/internal/ledgerclient"
	"github.com/raphi011/cbs/core/internal/parties"
	"github.com/raphi011/cbs/core/internal/postingrules"
	"github.com/raphi011/cbs/core/internal/products"
	"github.com/raphi011/cbs/core/internal/products/currentaccount"
	"github.com/raphi011/cbs/core/internal/suspense"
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
	"DefineMetadataField", "CreateHold", "CaptureHold", "ReleaseHold",
}

// RailOperations are the operations of Core that a rail adapter calls: what
// the allow-list of Core's service listener has to grant the Gateway's
// certificate. RailTypeCodes is the prefix of the type codes of the
// simulated rail, for the same listener.
var RailOperations = []string{
	"ResolveIdentifier", "ListEntities", "PostTransaction", "PostInternalTransaction", "CreateHold", "CaptureHold", "ReleaseHold", "OpenSuspenseItem",
}

const RailTypeCodes = "SIMRAIL_"

// OnboardingOperations are the operations of Core that the bank's onboarding
// system calls: it records the identity check and opens the account, which
// runs without a checker for it.
var OnboardingOperations = []string{"SetPartyStatus", "OpenAccount"}

// The template a tenant starts from. The tenant owns the data afterwards.
const (
	eurScale               = 2                  // given to the Ledger and kept by Core
	ProductCurrentAccount  = "current_account"  // for natural persons
	ProductBusinessAccount = "business_account" // the same terms, for legal persons
	EntityMain             = entities.Main      // the entity a tenant starts with
	TypeDeposit            = "DEPOSIT"          // cash in: debit cash clearing, credit the customer
	TypeWithdrawal         = "WITHDRAWAL"       // cash out: the reverse
	cashClearing           = "cash_clearing"
	adjustments            = "adjustments" // the other side of a manual adjustment
	feeIncome              = "fee_income"  // the other side of a fee
	glCash, glDeposits     = "1000", "2000"
	glAdjustments          = "2990"
	glFeeIncome            = "4000"

	// The simulated rail. A payment in is a credit from its settlement
	// account, a payment out a capture to it; the scheme's settlement moves
	// the day's total between that account and the nostro mirror.
	TypeRailCredit    = "SIMRAIL_CREDIT"     // payment in: debit settlement, credit the customer
	TypeRailDebit     = "SIMRAIL_DEBIT"      // payment out: the reverse
	TypeRailReturn    = "SIMRAIL_RETURN"     // a payment out that came back: as a payment in
	TypeRailSettleIn  = "SIMRAIL_SETTLE_IN"  // debit nostro, credit settlement
	TypeRailSettleOut = "SIMRAIL_SETTLE_OUT" // the reverse
	// TypeRailSuspense and a reason in capitals: a payment in that cannot be
	// applied, from settlement to the suspense account of the reason.
	TypeRailSuspense = "SIMRAIL_SUSPENSE_"
	railSettlement   = "simrail_settlement"
	railNostro       = "simrail_nostro"
	glNostro         = "1100"
	glRailSettlement = "1200"
	glSuspense       = "2900"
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
// adjustments, one for fee income, the simulated rail's settlement account
// and nostro mirror and a suspense account per reason, and the metadata
// fields of a payment; in Core the tenant, the asset, the entity with its
// number range, a product for each kind of party with its fee and the posting rules of deposits,
// withdrawals, adjustments, fees, the rail and suspense. A tenant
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
		// Issued now on every run: the keys are fixed, and what makes a
		// repeat safe past the window is each step's own check (D82).
		return &ledgerv1.CommandMeta{IdempotencyKey: "core-bootstrap:" + step, Actor: "core:bootstrap", IssuedAt: timestamppb.New(b.Clock.Now())}
	}
	ledgerCalendar, err := ledger.CreateCalendar(ctx, connect.NewRequest(&ledgerv1.CreateCalendarRequest{
		Meta: meta("calendar"), CurrentBusinessDate: today.Format(time.DateOnly),
	}))
	if err != nil {
		return fmt.Errorf("ledger: calendar: %w", err)
	}
	asset, err := ledger.CreateAsset(ctx, connect.NewRequest(&ledgerv1.CreateAssetRequest{
		Meta: meta("asset"), Code: "EUR", Class: ledgerv1.AssetClass_ASSET_CLASS_FIAT, Scale: eurScale, CalendarId: ledgerCalendar.Msg.GetCalendarId(),
	}))
	if err != nil {
		return fmt.Errorf("ledger: asset: %w", err)
	}
	entity, err := ledger.CreateEntity(ctx, connect.NewRequest(&ledgerv1.CreateEntityRequest{Meta: meta("entity"), Code: entities.Main}))
	if err != nil {
		return fmt.Errorf("ledger: entity: %w", err)
	}
	for field, class := range map[string]ledgerv1.Classification{
		api.MetaEndToEndRef: ledgerv1.Classification_CLASSIFICATION_NON_PERSONAL, api.MetaAnswersRef: ledgerv1.Classification_CLASSIFICATION_NON_PERSONAL,
		api.MetaSuspenseItem: ledgerv1.Classification_CLASSIFICATION_NON_PERSONAL, api.MetaCounterpartyName: ledgerv1.Classification_CLASSIFICATION_PERSONAL,
		api.MetaReferenceText: ledgerv1.Classification_CLASSIFICATION_PERSONAL, api.MetaIdentifier: ledgerv1.Classification_CLASSIFICATION_PERSONAL,
	} {
		_, err := ledger.DefineMetadataField(ctx, connect.NewRequest(&ledgerv1.DefineMetadataFieldRequest{
			Meta: meta("metadata:" + field), Field: field, Type: ledgerv1.MetadataType_METADATA_TYPE_STRING, Classification: class,
		}))
		if err != nil {
			return fmt.Errorf("ledger: metadata field %s: %w", field, err)
		}
	}
	var calendarID, assetID, entityID id.ID
	for text, to := range map[string]*id.ID{
		ledgerCalendar.Msg.GetCalendarId(): &calendarID, asset.Msg.GetAssetId(): &assetID, entity.Msg.GetEntityId(): &entityID,
	} {
		if *to, err = id.Parse(text); err != nil {
			return err
		}
	}
	// What the bank holds is debit-normal; what it owes, has earned or has
	// not yet applied is credit-normal.
	const debitNormal, creditNormal = postingrules.Debit, postingrules.Credit
	sides := map[string]string{
		cashClearing: debitNormal, railSettlement: debitNormal, railNostro: debitNormal,
		adjustments: creditNormal, feeIncome: creditNormal,
	}
	for _, reason := range suspense.Reasons {
		sides[suspense.AccountCode(reason)] = creditNormal
	}
	internal := map[string]id.ID{}
	for code, side := range sides {
		// Unchecked: an internal account has no balance constraint.
		opened, err := ledger.OpenAccount(ctx, connect.NewRequest(&ledgerv1.OpenAccountRequest{
			Meta: meta(code), EntityId: entity.Msg.GetEntityId(), AssetId: asset.Msg.GetAssetId(), NormalSide: postingrules.LedgerSide(side),
		}))
		if err != nil {
			return fmt.Errorf("ledger: %s: %w", code, err)
		}
		if internal[code], err = id.Parse(opened.Msg.GetAccountId()); err != nil {
			return err
		}
	}

	return router.InTx(ctx, func(tx pgx.Tx) error {
		if err := calendar.Create(ctx, tx, b.TenantID, calendarID, b.CutOff, b.Zone, today); err != nil {
			return err
		}
		terms.CalendarID = calendarID
		if err := assets.Create(ctx, tx, b.TenantID, "EUR", assetID, eurScale); err != nil {
			return err
		}
		err := entities.Create(ctx, tx, entities.Created{
			TenantID: b.TenantID, Code: entities.Main, EntityID: &entityID, Name: entities.Main, Country: ibanCountry,
			FunctionalCurrency: "EUR", BankCode: ibanBankCode, AccountDigits: ibanAccountDigits,
		})
		if err != nil {
			return err
		}
		if err := identifiers.CreateRange(ctx, tx, b.TenantID, entityID, ibanCountry, ibanBankCode, ibanAccountDigits); err != nil {
			return err
		}
		// A person signs alone for the own account; a company's rule comes
		// with its opening.
		alone := []products.SigningClause{{Classes: []string{"A"}, Signers: 1}}
		for code, ownerKind := range map[string]string{ProductCurrentAccount: parties.Natural, ProductBusinessAccount: parties.Legal} {
			signing := alone
			if ownerKind == parties.Legal {
				signing = nil
			}
			err = products.Create(ctx, tx, b.TenantID, id.New(b.Clock), code, products.KindCurrentAccount, []string{ownerKind}, signing, assetID, entityID, terms, b.Clock.Now())
			if err != nil {
				return err
			}
		}
		for code, ledgerAccountID := range internal {
			if err := postingrules.CreateCode(ctx, tx, b.TenantID, code, sides[code]); err != nil {
				return err
			}
			err = postingrules.CreateInternalAccount(ctx, tx, postingrules.InternalAccountRow{
				TenantID: b.TenantID, Code: code, AssetID: assetID, EntityID: entityID, LedgerAccountID: ledgerAccountID,
			})
			if err != nil {
				return err
			}
		}
		// The customer's leg first: its posting is the first of the transaction.
		const debit, credit = postingrules.Debit, postingrules.Credit
		customer, account := postingrules.Customer, postingrules.Internal
		rules := map[string][]postingrules.NewLeg{
			TypeDeposit:                   {customer(credit, glDeposits), account(debit, cashClearing, glCash)},
			TypeWithdrawal:                {customer(debit, glDeposits), account(credit, cashClearing, glCash)},
			postingrules.AdjustmentCredit: {customer(credit, glDeposits), account(debit, adjustments, glAdjustments)},
			postingrules.AdjustmentDebit:  {customer(debit, glDeposits), account(credit, adjustments, glAdjustments)},
			postingrules.Fee:              {customer(debit, glDeposits), account(credit, feeIncome, glFeeIncome)},
			TypeRailCredit:                {customer(credit, glDeposits), account(debit, railSettlement, glRailSettlement)},
			TypeRailDebit:                 {customer(debit, glDeposits), account(credit, railSettlement, glRailSettlement)},
			TypeRailReturn:                {customer(credit, glDeposits), account(debit, railSettlement, glRailSettlement)},
			TypeRailSettleIn:              {account(debit, railNostro, glNostro), account(credit, railSettlement, glRailSettlement)},
			TypeRailSettleOut:             {account(debit, railSettlement, glRailSettlement), account(credit, railNostro, glNostro)},
		}
		for _, reason := range suspense.Reasons {
			held, open := suspense.AccountCode(reason), TypeRailSuspense+strings.ToUpper(reason)
			rules[open] = []postingrules.NewLeg{account(debit, railSettlement, glRailSettlement), account(credit, held, glSuspense)}
			rules[suspense.ReturnTypeCode(open)] = []postingrules.NewLeg{account(debit, held, glSuspense), account(credit, railSettlement, glRailSettlement)}
			rules[suspense.ApplyTypeCode(reason)] = []postingrules.NewLeg{customer(credit, glDeposits), account(debit, held, glSuspense)}
		}
		for typeCode, legs := range rules {
			if err := postingrules.CreateRule(ctx, tx, b.TenantID, typeCode, legs...); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetStaffRole gives the subject of an identity provider's token a tenant,
// a role in it, maker or checker, and the legal entities they work for, by
// code, replacing what it had. Without codes they work for every entity,
// also one created later. It needs core_owner.
func SetStaffRole(ctx context.Context, ownerDSN, subject string, tenantID id.ID, role string, entityCodes ...string) error {
	owner, err := pgxpool.New(ctx, ownerDSN)
	if err != nil {
		return err
	}
	defer owner.Close()
	router := tenant.Router{Default: owner}
	return router.InTx(tenant.With(ctx, tenantID), func(tx pgx.Tx) error {
		var ids []id.ID
		for _, code := range entityCodes {
			e, err := entities.ByCode(ctx, tx, code)
			if err != nil || e.EntityID == nil {
				return fmt.Errorf("entity %q: unknown, or the Ledger does not have it yet: %w", code, err)
			}
			ids = append(ids, *e.EntityID)
		}
		return authz.SetRole(ctx, tx, subject, tenantID, authz.Role(role), len(ids) == 0, ids)
	})
}
