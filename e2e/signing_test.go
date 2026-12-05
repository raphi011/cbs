package e2e

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	coreapp "github.com/raphi011/cbs/core/app"
)

const (
	classA = corev1.SigningClass_SIGNING_CLASS_A
	classB = corev1.SigningClass_SIGNING_CLASS_B
)

var signingClassName = map[corev1.SigningClass]string{classA: "A", classB: "B"}

// clause is "signers of the classes, up to limit"; no limit: any amount.
func clause(signers int32, limit string, classes ...corev1.SigningClass) *corev1.SigningClause {
	return &corev1.SigningClause{Classes: classes, Signers: signers, AmountLimit: limit}
}

// signing is an account's rule and who signs for it, as text.
func signing(a *corev1.Account) string {
	var b strings.Builder
	fmt.Fprintf(&b, "v%d", a.SigningRuleVersion)
	for _, c := range a.SigningRule {
		fmt.Fprintf(&b, " %d of", c.Signers)
		for _, class := range c.Classes {
			b.WriteString(" " + signingClassName[class])
		}
		if c.AmountLimit != "" {
			b.WriteString(" to " + c.AmountLimit)
		}
		b.WriteString(";")
	}
	for _, p := range a.Parties {
		if class := signingClassName[p.SigningClass]; class != "" {
			b.WriteString(" " + p.PartyId + "=" + class)
		}
	}
	return b.String()
}

// An account has a signing rule that its signers can fulfil, from its
// opening on and through every change of the rule and of the roles (ch. 9).
func TestSigningRule(t *testing.T) {
	e := newEnv(t)
	account := e.open()
	if got := signing(e.account(account)); got != "v1 1 of A; "+party+"=A" {
		t.Fatalf("a person's account: %s", got)
	}
	rule := func(clauses ...*corev1.SigningClause) *corev1.SetSigningRuleResponse {
		t.Helper()
		return call(t, e.c.SetSigningRule, &corev1.SetSigningRuleRequest{Meta: e.meta(), AccountId: account, Clauses: clauses})
	}
	role := func(partyID string, r corev1.PartyRole, class corev1.SigningClass) *corev1.SetPartyRoleResponse {
		t.Helper()
		return call(t, e.c.SetPartyRole, &corev1.SetPartyRoleRequest{
			Meta: e.meta(), AccountId: account, PartyId: partyID, Role: r, SigningClass: class, Remove: r == corev1.PartyRole_PARTY_ROLE_UNSPECIFIED,
		})
	}

	// A rule its one signer cannot fulfil, and nothing is asked of a checker.
	for name, resp := range map[string]*corev1.SetSigningRuleResponse{
		"two of A":      rule(clause(2, "", classA)),
		"one of B":      rule(clause(1, "", classB)),
		"a small one B": rule(clause(1, "100", classB), clause(1, "", classA)),
	} {
		if resp.RejectionReason != "signing_rule_unsatisfiable" || resp.ApprovalId != "" {
			t.Errorf("%s: %v", name, resp)
		}
	}
	for name, clauses := range map[string][]*corev1.SigningClause{
		"no clause":           nil,
		"no clause for more":  {clause(1, "100", classA)},
		"a class twice":       {clause(1, "", classA, classA)},
		"no class":            {clause(1, "")},
		"an unknown class":    {clause(1, "", 7)},
		"nobody signs":        {clause(0, "", classA)},
		"a crowd":             {clause(10, "", classA)},
		"an amount of zero":   {clause(1, "0", classA), clause(1, "", classA)},
		"an amount in euros":  {clause(1, "10.50", classA), clause(1, "", classA)},
		"more than 8 clauses": slices.Repeat([]*corev1.SigningClause{clause(1, "", classA)}, 9),
	} {
		if code := codeOf(e.c.SetSigningRule, &corev1.SetSigningRuleRequest{Meta: e.meta(), AccountId: account, Clauses: clauses}); code != connect.CodeInvalidArgument {
			t.Errorf("%s: %v", name, code)
		}
	}

	// A second holder who signs as B, then a rule for the two of them.
	e.known("p9")
	e.approve(role("p9", corev1.PartyRole_PARTY_ROLE_JOINT_HOLDER, classB).ApprovalId)
	asked := rule(clause(1, "1000000", classA), clause(2, "", classA, classB))
	if got := signing(e.account(account)); asked.ApprovalId == "" || got != "v1 1 of A; p9=B "+party+"=A" {
		t.Fatalf("the request alone changed the rule: %v, %s", asked, got)
	}
	e.approve(asked.ApprovalId)
	const two = "v2 1 of A to 1000000; 2 of A B; p9=B " + party + "=A"
	if got := signing(e.account(account)); got != two {
		t.Fatalf("the rule: %s", got)
	}
	// The same rule again is no new version.
	e.approve(rule(clause(1, "1000000", classA), clause(2, "", classA, classB)).ApprovalId)
	if got := signing(e.account(account)); got != two {
		t.Errorf("the same rule again: %s", got)
	}

	// The rule needs both: neither can go or stop signing.
	for name, resp := range map[string]*corev1.SetPartyRoleResponse{
		"remove the holder":            role("p9", 0, 0),
		"the holder as beneficiary":    role("p9", corev1.PartyRole_PARTY_ROLE_BENEFICIARY, 0),
		"the holder without a class":   role("p9", corev1.PartyRole_PARTY_ROLE_JOINT_HOLDER, 0),
		"the owner without a class":    role(party, corev1.PartyRole_PARTY_ROLE_OWNER, 0),
		"the owner as B, nobody is A":  role(party, corev1.PartyRole_PARTY_ROLE_OWNER, classB),
		"the holder as A, enough of A": nil,
	} {
		if resp != nil && (resp.RejectionReason != "signing_rule_unsatisfiable" || resp.ApprovalId != "") {
			t.Errorf("%s: %v", name, resp)
		}
	}
	e.approve(role("p9", corev1.PartyRole_PARTY_ROLE_JOINT_HOLDER, classA).ApprovalId)
	// Asked while it could run, approved when it no longer can.
	late := role("p9", 0, 0)
	if late.RejectionReason != "signing_rule_unsatisfiable" {
		t.Errorf("removing one of the two the rule needs: %v", late)
	}
	e.approve(rule(clause(1, "", classA)).ApprovalId)
	gone, stricter := role("p9", 0, 0), rule(clause(2, "", classA))
	e.approve(gone.ApprovalId)
	if got := e.decide(stricter.ApprovalId).RejectionReason; got != "signing_rule_unsatisfiable" {
		t.Errorf("a rule approved after its second signer left: %q", got)
	}
	if got := signing(e.account(account)); got != "v3 1 of A; "+party+"=A" {
		t.Errorf("at the end: %s", got)
	}
	type versions struct{ N int64 }
	if got := query[versions](e, "SELECT count(DISTINCT version) FROM signing_rule_clauses WHERE account_id = $1", account)[0].N; got != 3 {
		t.Errorf("%d versions of the rule are kept, want 3", got)
	}
}

// Who signs at the opening: the owner under the product's rule, or the
// signers and the rule the opening names. A company's account has no rule
// to start from.
func TestSigningAtOpening(t *testing.T) {
	e := newEnv(t)
	for id, kind := range map[string]corev1.PartyKind{
		"acme": corev1.PartyKind_PARTY_KIND_LEGAL, "holding": corev1.PartyKind_PARTY_KIND_LEGAL,
		"director": corev1.PartyKind_PARTY_KIND_NATURAL, "cfo": corev1.PartyKind_PARTY_KIND_NATURAL,
		"child": corev1.PartyKind_PARTY_KIND_NATURAL, "guardian": corev1.PartyKind_PARTY_KIND_NATURAL,
	} {
		call(t, e.c.SetPartyStatus, &corev1.SetPartyStatusRequest{Meta: e.meta(), PartyId: id, Kind: kind, Status: corev1.PartyStatus_PARTY_STATUS_VERIFIED})
	}
	signer := func(partyID string, class corev1.SigningClass) *corev1.AccountSigner {
		return &corev1.AccountSigner{PartyId: partyID, SigningClass: class}
	}
	open := func(product, owner string, signers []*corev1.AccountSigner, rule ...*corev1.SigningClause) *corev1.OpenAccountResponse {
		t.Helper()
		return call(t, e.c.OpenAccount, &corev1.OpenAccountRequest{
			Meta: e.meta(), ProductCode: product, EntityCode: coreapp.EntityMain, PartyId: owner, Signers: signers, SigningRule: rule,
		})
	}
	business, current := coreapp.ProductBusinessAccount, coreapp.ProductCurrentAccount
	director := []*corev1.AccountSigner{signer("director", classA)}
	for name, resp := range map[string]*corev1.OpenAccountResponse{
		"signing_rule_required":                          open(business, "acme", director),
		"signing_rule_required, no signers either":       open(business, "acme", nil),
		"signing_rule_unsatisfiable, nobody signs":       open(business, "acme", nil, clause(1, "", classA)),
		"signing_rule_unsatisfiable, the wrong class":    open(business, "acme", director, clause(1, "", classB)),
		"signing_rule_unsatisfiable, one of two":         open(business, "acme", director, clause(1, "100", classA), clause(2, "", classA)),
		"signing_rule_unsatisfiable, the product's rule": open(current, "child", []*corev1.AccountSigner{signer("guardian", classB)}),
		"signatory_not_natural":                          open(business, "acme", []*corev1.AccountSigner{signer("holding", classA)}, clause(1, "", classA)),
		"signatory_not_natural, the company itself":      open(business, "acme", []*corev1.AccountSigner{signer("acme", classA)}, clause(1, "", classA)),
		"party_not_found":                                open(business, "acme", []*corev1.AccountSigner{signer("nobody", classA)}, clause(1, "", classA)),
	} {
		if want, _, _ := strings.Cut(name, ","); resp.RejectionReason != want || resp.ApprovalId != "" || resp.Iban != "" {
			t.Errorf("%s: %v", name, resp)
		}
	}
	for name, req := range map[string]*corev1.OpenAccountRequest{
		"a signer twice":          {Signers: []*corev1.AccountSigner{signer("director", classA), signer("director", classB)}},
		"a signer without class":  {Signers: []*corev1.AccountSigner{signer("director", 0)}},
		"a signer without a name": {Signers: []*corev1.AccountSigner{signer("", classA)}},
		"a rule with a gap":       {SigningRule: []*corev1.SigningClause{clause(1, "100", classA)}},
	} {
		req.Meta, req.ProductCode, req.EntityCode, req.PartyId = e.meta(), business, coreapp.EntityMain, "acme"
		if code := codeOf(e.c.OpenAccount, req); code != connect.CodeInvalidArgument {
			t.Errorf("%s: %v", name, code)
		}
	}

	// A company: the director alone up to 5,000.00, with the CFO above.
	company := e.approve(open(business, "acme", []*corev1.AccountSigner{signer("director", classA), signer("cfo", classB)},
		clause(1, "500000", classA), clause(2, "", classA, classB)).ApprovalId).AccountId
	a := e.account(company)
	if got := signing(a); a.Status != "active" || got != "v1 1 of A to 500000; 2 of A B; cfo=B director=A" {
		t.Errorf("the company's account: %s, %s", a.Status, got)
	}
	roles := map[string]corev1.PartyRole{}
	for _, p := range a.Parties {
		roles[p.PartyId] = p.Role
	}
	if len(roles) != 3 || roles["acme"] != corev1.PartyRole_PARTY_ROLE_OWNER || roles["director"] != corev1.PartyRole_PARTY_ROLE_SIGNATORY || roles["cfo"] != corev1.PartyRole_PARTY_ROLE_SIGNATORY {
		t.Errorf("the company's parties: %v", roles)
	}
	// A minor: the guardian signs under the product's rule, the owner does not.
	minor := e.approve(open(current, "child", []*corev1.AccountSigner{signer("guardian", classA)}).ApprovalId).AccountId
	if got := signing(e.account(minor)); got != "v1 1 of A; guardian=A" {
		t.Errorf("the minor's account: %s", got)
	}
	// An owner who signs with a second person, by a rule of their own.
	both := e.approve(open(current, "guardian", []*corev1.AccountSigner{signer("guardian", classA), signer("director", classA)}, clause(2, "", classA)).ApprovalId).AccountId
	if got := signing(e.account(both)); got != "v1 2 of A; director=A guardian=A" {
		t.Errorf("two who sign together: %s", got)
	}
}
