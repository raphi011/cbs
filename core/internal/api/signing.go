package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/core/internal/commandlog"
	"github.com/raphi011/cbs/core/internal/parties"
	"github.com/raphi011/cbs/core/internal/products"
	"github.com/raphi011/cbs/platform/money"
)

// The signing rule of an account (ch. 9, book D18): who signs is a class
// on the party's role, the rule is clauses of classes. Nothing asks for a
// signature yet (G209); what is kept here is that a rule is well formed and
// that the account's signers can fulfil it.

const (
	maxClauses = 8
	maxSigners = 9
)

var signingClasses = map[corev1.SigningClass]string{
	corev1.SigningClass_SIGNING_CLASS_A: "A", corev1.SigningClass_SIGNING_CLASS_B: "B",
}

func signingClass(name string) corev1.SigningClass {
	for class, n := range signingClasses {
		if n == name {
			return class
		}
	}
	return corev1.SigningClass_SIGNING_CLASS_UNSPECIFIED
}

// validRule checks the form of a rule; none is a valid form.
func validRule(field string, clauses []*corev1.SigningClause) error {
	if len(clauses) > maxClauses {
		return invalid("%s: at most %d clauses", field, maxClauses)
	}
	anyAmount := len(clauses) == 0
	for i, c := range clauses {
		classes := c.GetClasses()
		if len(classes) == 0 || len(classes) > len(signingClasses) || len(slices.Compact(slices.Sorted(slices.Values(classes)))) != len(classes) {
			return invalid("%s[%d].classes: 1 or 2 classes, each once", field, i)
		}
		for _, class := range classes {
			if signingClasses[class] == "" {
				return invalid("%s[%d].classes: must be A or B", field, i)
			}
		}
		if c.GetSigners() < 1 || c.GetSigners() > maxSigners {
			return invalid("%s[%d].signers: must be 1 to %d", field, i, maxSigners)
		}
		if c.GetAmountLimit() == "" {
			anyAmount = true
		} else if limit, err := money.Parse(c.GetAmountLimit()); err != nil || limit.Sign() <= 0 {
			return invalid("%s[%d].amount_limit: must be an integer greater than 0, or empty", field, i)
		}
	}
	if !anyAmount {
		return invalid("%s: one clause must be without an amount", field)
	}
	return nil
}

// fulfils says whether signers of these classes are enough for every
// clause of the rule.
func fulfils(clauses []*corev1.SigningClause, signers []corev1.SigningClass) bool {
	for _, c := range clauses {
		n := int32(0)
		for _, class := range signers {
			if slices.Contains(c.GetClasses(), class) {
				n++
			}
		}
		if n < c.GetSigners() {
			return false
		}
	}
	return true
}

// ruleText is a rule in one line, for the hash of a command.
func ruleText(clauses []*corev1.SigningClause) string {
	var b strings.Builder
	for _, c := range clauses {
		fmt.Fprintf(&b, "%v/%d/%s;", c.GetClasses(), c.GetSigners(), c.GetAmountLimit())
	}
	return b.String()
}

func storedClauses(clauses []*corev1.SigningClause) []parties.Clause {
	var out []parties.Clause
	for _, c := range clauses {
		s := parties.Clause{Signers: c.GetSigners()}
		for _, class := range c.GetClasses() {
			s.Classes = append(s.Classes, signingClasses[class])
		}
		if c.GetAmountLimit() != "" {
			limit, _ := money.Parse(c.GetAmountLimit()) // validRule parsed it
			s.AmountLimit = &limit
		}
		out = append(out, s)
	}
	return out
}

func shownClauses(clauses []parties.Clause) []*corev1.SigningClause {
	var out []*corev1.SigningClause
	for _, c := range clauses {
		s := &corev1.SigningClause{Signers: c.Signers}
		for _, class := range c.Classes {
			s.Classes = append(s.Classes, signingClass(class))
		}
		if c.AmountLimit != nil {
			s.AmountLimit = c.AmountLimit.String()
		}
		out = append(out, s)
	}
	return out
}

func eventClauses(clauses []parties.Clause) []*eventsv1.SigningClause {
	var out []*eventsv1.SigningClause
	for _, c := range clauses {
		s := &eventsv1.SigningClause{Classes: c.Classes, Signers: c.Signers}
		if c.AmountLimit != nil {
			s.AmountLimit = c.AmountLimit.String()
		}
		out = append(out, s)
	}
	return out
}

// signersOf are the classes of the parties that sign for an account, with
// one party's class replaced: empty takes it out.
func signersOf(roles []parties.Role, partyID, class string) []corev1.SigningClass {
	var out []corev1.SigningClass
	for _, r := range roles {
		if r.PartyID != partyID && r.SigningClass != nil {
			out = append(out, signingClass(*r.SigningClass))
		}
	}
	if class != "" {
		out = append(out, signingClass(class))
	}
	return out
}

// openingSigners is who signs for an account being opened and under which
// rule: what the request says, or the owner as A under the product's rule.
func openingSigners(ctx context.Context, tx pgx.Tx, open *corev1.OpenAccountRequest, product products.Version) (signers []*corev1.AccountSigner, rule []*corev1.SigningClause, rejection string, err error) {
	signers, rule = open.GetSigners(), open.GetSigningRule()
	if len(signers) == 0 && len(rule) == 0 {
		signers = []*corev1.AccountSigner{{PartyId: open.GetPartyId(), SigningClass: corev1.SigningClass_SIGNING_CLASS_A}}
	}
	if len(rule) == 0 {
		given, err := products.SigningRule(ctx, tx, product.ProductID, product.Version)
		if err != nil {
			return nil, nil, "", err
		}
		if len(given) == 0 {
			return nil, nil, "signing_rule_required", nil
		}
		for _, c := range given {
			rule = append(rule, shownClauses([]parties.Clause{parties.Clause(c)})...)
		}
	}
	var classes []corev1.SigningClass
	for _, s := range signers {
		if rejection, err := signs(ctx, tx, s.GetPartyId()); err != nil || rejection != "" {
			return nil, nil, rejection, err
		}
		classes = append(classes, s.GetSigningClass())
	}
	if !fulfils(rule, classes) {
		return nil, nil, "signing_rule_unsatisfiable", nil
	}
	return signers, rule, "", nil
}

// signs says why a party cannot sign: only a known natural person does
// (book D18).
func signs(ctx context.Context, tx pgx.Tx, partyID string) (rejection string, err error) {
	kind, err := parties.Kind(ctx, tx, partyID)
	switch {
	case errors.Is(err, parties.ErrNotFound):
		return "party_not_found", nil
	case err != nil:
		return "", err
	case kind != parties.Natural:
		return "signatory_not_natural", nil
	}
	return "", nil
}

func (s *Service) SetSigningRule(ctx context.Context, req *connect.Request[corev1.SetSigningRuleRequest]) (*connect.Response[corev1.SetSigningRuleResponse], error) {
	m := req.Msg
	accountID, err := parseID("account_id", m.GetAccountId())
	if err != nil {
		return nil, err
	}
	if len(m.GetClauses()) == 0 {
		return nil, invalid("clauses: must be set")
	}
	if err := validRule("clauses", m.GetClauses()); err != nil {
		return nil, err
	}
	resp := &corev1.SetSigningRuleResponse{}
	err = s.request(ctx, req, m.GetMeta(), commandlog.Hash("SetSigningRule", accountID.String(), ruleText(m.GetClauses())), resp, &accountID,
		&corev1.PendingCommand{Command: &corev1.PendingCommand_SetSigningRule{SetSigningRule: m}},
		func(rejection, approvalID string) { resp.RejectionReason, resp.ApprovalId = rejection, approvalID })
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// sameRule compares two rules clause by clause.
func sameRule(a, b []*corev1.SigningClause) bool {
	return slices.EqualFunc(a, b, func(x, y *corev1.SigningClause) bool { return proto.Equal(x, y) })
}
