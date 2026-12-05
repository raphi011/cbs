package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"google.golang.org/protobuf/types/known/timestamppb"

	ledgerv1 "github.com/raphi011/cbs/api/gen/cbs/ledger/v1"
	"github.com/raphi011/cbs/core/internal/assets"
	"github.com/raphi011/cbs/core/internal/commandlog"
	"github.com/raphi011/cbs/core/internal/entities"
	"github.com/raphi011/cbs/core/internal/identifiers"
	"github.com/raphi011/cbs/core/internal/intents"
	"github.com/raphi011/cbs/core/internal/postingrules"
	"github.com/raphi011/cbs/core/internal/products"
	"github.com/raphi011/cbs/core/internal/scheduler"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
)

// As the tables check them.
var (
	countryCode = regexp.MustCompile(`^[A-Z]{2}$`)
	bankCode    = regexp.MustCompile(`^[0-9A-Z]{1,12}$`)
)

// entity finds an entity the Ledger has by its code.
func entity(ctx context.Context, tx pgx.Tx, code string) (e entities.Entity, rejection string, err error) {
	e, err = entities.ByCode(ctx, tx, code)
	if errors.Is(err, entities.ErrNotFound) || err == nil && e.EntityID == nil {
		return e, "entity_not_found", nil
	}
	return e, "", err
}

// productOf finds the product an opening names.
func productOf(ctx context.Context, tx pgx.Tx, open *corev1.OpenAccountRequest) (p products.Version, rejection string, err error) {
	e, rejection, err := entity(ctx, tx, open.GetEntityCode())
	if err != nil || rejection != "" {
		return p, rejection, err
	}
	p, err = products.Latest(ctx, tx, *e.EntityID, open.GetProductCode())
	if errors.Is(err, products.ErrNotFound) {
		return p, "product_not_found", nil
	}
	return p, "", err
}

func (s *Service) CreateEntity(ctx context.Context, req *connect.Request[corev1.CreateEntityRequest]) (*connect.Response[corev1.CreateEntityResponse], error) {
	m := req.Msg
	for field, value := range map[string]string{"code": m.GetCode(), "name": m.GetName(), "functional_currency": m.GetFunctionalCurrency()} {
		if err := text(field, value); err != nil {
			return nil, err
		}
	}
	switch {
	case !countryCode.MatchString(m.GetCountry()):
		return nil, invalid("country: must be two capital letters")
	case !bankCode.MatchString(m.GetBankCode()):
		return nil, invalid("bank_code: must be 1 to 12 digits or capital letters")
	case m.GetAccountDigits() < 1 || m.GetAccountDigits() > 18:
		return nil, invalid("account_digits: must be 1 to 18")
	}
	resp := &corev1.CreateEntityResponse{}
	hash := commandlog.Hash("CreateEntity", m.GetCode(), m.GetName(), m.GetCountry(), m.GetFunctionalCurrency(), m.GetBankCode(), fmt.Sprint(m.GetAccountDigits()))
	pending := &corev1.PendingCommand{Command: &corev1.PendingCommand_CreateEntity{CreateEntity: m}}
	err := s.request(ctx, req, m.GetMeta(), hash, resp, nil, pending, func(rejection, approvalID string) {
		resp.RejectionReason, resp.ApprovalId = rejection, approvalID
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// checkEntity says why an entity cannot be created as things are.
func checkEntity(ctx context.Context, tx pgx.Tx, c *corev1.CreateEntityRequest) (rejection string, err error) {
	if _, err := entities.ByCode(ctx, tx, c.GetCode()); err == nil {
		return "entity_code_exists", nil
	} else if !errors.Is(err, entities.ErrNotFound) {
		return "", err
	}
	if active, err := assets.IsActive(ctx, tx, c.GetFunctionalCurrency()); err != nil || !active {
		return "asset_not_found", err
	}
	if taken, err := entities.BankCodeTaken(ctx, tx, c.GetCountry(), c.GetBankCode()); err != nil || taken {
		return "bank_code_exists", err
	}
	return "", nil
}

// beginEntity takes the code and the bank code of an approved entity and
// asks the Ledger for it.
func beginEntity(ctx context.Context, tx pgx.Tx, tenantID id.ID, c *corev1.CreateEntityRequest, ledgerMeta *ledgerv1.CommandMeta) (p prepared, err error) {
	free, err := entities.Begin(ctx, tx, entities.New{
		TenantID: tenantID, Code: c.GetCode(), Name: c.GetName(), Country: c.GetCountry(),
		FunctionalCurrency: c.GetFunctionalCurrency(), BankCode: c.GetBankCode(), AccountDigits: c.GetAccountDigits(),
	})
	if err != nil {
		return p, err
	}
	if !free { // taken since the check, by an approval that ran beside this one
		p.rejection, err = checkEntity(ctx, tx, c)
		p.rejection = cmp.Or(p.rejection, "entity_code_exists")
		return p, err
	}
	p.ledgerRequest = &ledgerv1.CreateEntityRequest{Meta: ledgerMeta, Code: c.GetCode()}
	return p, nil
}

// applyCreateEntity records the Ledger's id of an approved entity and
// starts its number range. The entity stays creating until InternalAccounts
// has run for it.
func applyCreateEntity(ctx context.Context, _ *Service, tx pgx.Tx, in intents.Intent, answer proto.Message) (proto.Message, string, error) {
	var sent ledgerv1.CreateEntityRequest
	if err := proto.Unmarshal(in.LedgerRequest, &sent); err != nil {
		return nil, "", err
	}
	entityID, err := id.Parse(answer.(*ledgerv1.CreateEntityResponse).GetEntityId())
	if err != nil {
		return nil, "", fmt.Errorf("intent %s: %w", in.IntentID, err)
	}
	e, err := entities.ByCode(ctx, tx, sent.GetCode())
	if err != nil {
		return nil, "", fmt.Errorf("intent %s: entity %s: %w", in.IntentID, sent.GetCode(), err)
	}
	if err := entities.SetID(ctx, tx, sent.GetCode(), entityID); err != nil {
		return nil, "", err
	}
	err = identifiers.CreateRange(ctx, tx, in.TenantID, entityID, e.Country, e.BankCode, e.AccountDigits)
	return &corev1.ApproveResponse{}, "", err
}

// InternalAccounts opens, for the job's tenant, every internal account the
// posting rules name that an entity lacks in an active asset, and makes the
// entities that were waiting for theirs active. The Ledger's key is fixed
// by entity, asset and code, so the job can run any number of times.
func (s *Service) InternalAccounts(ctx context.Context, job scheduler.OpenInternalAccounts) error {
	tenantID, err := id.Parse(job.TenantID)
	if err != nil {
		return err
	}
	ctx = tenant.With(ctx, tenantID)
	var unfinished []id.ID
	var accounts []postingrules.InternalAccountRow
	var sides []string
	err = s.router.InTx(ctx, func(tx pgx.Tx) error {
		// The entities first: what is missing is then read with them in it.
		if unfinished, err = entities.Unfinished(ctx, tx); err != nil {
			return err
		}
		missing, err := postingrules.Missing(ctx, tx)
		for _, m := range missing {
			accounts = append(accounts, postingrules.InternalAccountRow{TenantID: tenantID, Code: m.Code, AssetID: m.AssetID, EntityID: m.EntityID})
			sides = append(sides, m.NormalSide)
		}
		return err
	})
	if err != nil {
		return err
	}
	for i, a := range accounts {
		// Unchecked: an internal account has no balance constraint.
		resp, err := s.ledger.OpenAccount(ctx, connect.NewRequest(&ledgerv1.OpenAccountRequest{
			Meta: &ledgerv1.CommandMeta{
				IdempotencyKey: "core:internal-account:" + a.EntityID.String() + ":" + a.AssetID.String() + ":" + a.Code, Actor: schedulerActor,
				IssuedAt: timestamppb.New(s.clock.Now()),
			},
			EntityId: a.EntityID.String(), AssetId: a.AssetID.String(), NormalSide: postingrules.LedgerSide(sides[i]),
		}))
		if err != nil {
			return fmt.Errorf("ledger: %s: %w", a.Code, err)
		}
		if accounts[i].LedgerAccountID, err = id.Parse(resp.Msg.GetAccountId()); err != nil {
			return err
		}
	}
	return s.router.InTx(ctx, func(tx pgx.Tx) error {
		for _, a := range accounts {
			if err := postingrules.CreateInternalAccount(ctx, tx, a); err != nil {
				return err
			}
		}
		for _, entityID := range unfinished {
			if err := entities.Activate(ctx, tx, entityID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) CopyProduct(ctx context.Context, req *connect.Request[corev1.CopyProductRequest]) (*connect.Response[corev1.CopyProductResponse], error) {
	m := req.Msg
	for field, value := range map[string]string{
		"product_code": m.GetProductCode(), "from_entity_code": m.GetFromEntityCode(), "to_entity_code": m.GetToEntityCode(),
	} {
		if err := text(field, value); err != nil {
			return nil, err
		}
	}
	resp := &corev1.CopyProductResponse{}
	hash := commandlog.Hash("CopyProduct", m.GetProductCode(), m.GetFromEntityCode(), m.GetToEntityCode())
	err := s.run(ctx, req.Header(), m.GetMeta(), "CopyProduct", hash, resp,
		func(tx pgx.Tx, tenantID id.ID, _ *ledgerv1.CommandMeta) (prepared, error) {
			var err error
			resp.RejectionReason, err = s.copyProduct(ctx, tx, tenantID, m)
			return prepared{rejection: resp.RejectionReason}, err
		})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) copyProduct(ctx context.Context, tx pgx.Tx, tenantID id.ID, m *corev1.CopyProductRequest) (rejection string, err error) {
	from, rejection, err := entity(ctx, tx, m.GetFromEntityCode())
	if err != nil || rejection != "" {
		return rejection, err
	}
	to, rejection, err := entity(ctx, tx, m.GetToEntityCode())
	if err != nil || rejection != "" {
		return rejection, err
	}
	if err := entitled(ctx, *from.EntityID, *to.EntityID); err != nil {
		return "", err
	}
	// Until then it may lack the internal accounts the product posts to.
	if to.Status != entities.Active {
		return "entity_not_active", nil
	}
	v, err := products.Latest(ctx, tx, *from.EntityID, m.GetProductCode())
	if errors.Is(err, products.ErrNotFound) {
		return "product_not_found", nil
	} else if err != nil {
		return "", err
	}
	if _, err := products.Latest(ctx, tx, *to.EntityID, m.GetProductCode()); err == nil {
		return "product_exists", nil
	} else if !errors.Is(err, products.ErrNotFound) {
		return "", err
	}
	terms, err := products.TermsOf(ctx, tx, v.ProductID, v.Version)
	if err != nil {
		return "", err
	}
	signing, err := products.SigningRule(ctx, tx, v.ProductID, v.Version)
	if err != nil {
		return "", err
	}
	return "", products.Create(ctx, tx, tenantID, id.New(s.clock), v.Code, v.Kind, v.OwnerKinds, signing, v.AssetID, *to.EntityID, terms, s.clock.Now())
}

func (s *Service) ListEntities(ctx context.Context, _ *connect.Request[corev1.ListEntitiesRequest]) (*connect.Response[corev1.ListEntitiesResponse], error) {
	out := &corev1.ListEntitiesResponse{}
	err := s.inTx(ctx, func(tx pgx.Tx, _ id.ID) error {
		list, err := entities.List(ctx, tx)
		for _, e := range list {
			item := &corev1.Entity{
				Code: e.Code, Name: e.Name, Country: e.Country, FunctionalCurrency: e.FunctionalCurrency, Status: e.Status,
				BankCode: e.BankCode, AccountDigits: e.AccountDigits,
			}
			if e.EntityID != nil {
				item.EntityId = e.EntityID.String()
			}
			out.Entities = append(out.Entities, item)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}
