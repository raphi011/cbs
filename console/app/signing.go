package app

import (
	"fmt"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
)

// A signing rule as staff read and type it: "1 of A up to 5000.00; 2 of A B".

var signingClasses = map[string]corev1.SigningClass{"A": corev1.SigningClass_SIGNING_CLASS_A, "B": corev1.SigningClass_SIGNING_CLASS_B}

// className is "" for a party that does not sign.
func className(c corev1.SigningClass) string {
	for name, class := range signingClasses {
		if class == c {
			return name
		}
	}
	return ""
}

func signsAs(c corev1.SigningClass) string {
	if name := className(c); name != "" {
		return ", signs as " + name
	}
	return ""
}

// rule shows a rule, amounts with the asset's code.
func (u unit) rule(clauses []*corev1.SigningClause) string {
	var out []string
	for _, c := range clauses {
		var classes []string
		for _, class := range c.GetClasses() {
			classes = append(classes, className(class))
		}
		text := strconv.Itoa(int(c.GetSigners())) + " of " + strings.Join(classes, " ")
		if c.GetAmountLimit() != "" {
			text += " up to " + u.withCode(c.GetAmountLimit())
		}
		out = append(out, text)
	}
	return strings.Join(out, "; ")
}

func badRule(format string, args ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("signing rule: "+format, args...))
}

// readRule is the rule staff typed: clauses apart by ";", each "N of A B"
// with "up to AMOUNT" if it has a limit. Core checks what the rule says.
func (u unit) readRule(typed string) ([]*corev1.SigningClause, error) {
	var out []*corev1.SigningClause
	for text := range strings.SplitSeq(typed, ";") {
		words := strings.Fields(text)
		if len(words) == 0 {
			continue
		}
		n, err := strconv.Atoi(words[0])
		if err != nil || len(words) < 3 || words[1] != "of" {
			return nil, badRule(`%q: want "N of A B" or "N of A up to AMOUNT"`, strings.TrimSpace(text))
		}
		c := &corev1.SigningClause{Signers: int32(n)}
		words = words[2:]
		for len(words) > 0 && words[0] != "up" {
			class, ok := signingClasses[words[0]]
			if !ok {
				return nil, badRule("%q: a class is A or B", words[0])
			}
			c.Classes, words = append(c.Classes, class), words[1:]
		}
		if len(words) > 0 {
			if len(words) != 3 || words[1] != "to" {
				return nil, badRule(`%q: want "up to AMOUNT"`, strings.Join(words, " "))
			}
			if u.Code == "" {
				return nil, badRule("an amount is set on the account's page, once the account is open")
			}
			if c.AmountLimit, err = u.read("signing rule", words[2]); err != nil {
				return nil, err
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// readSigners is who signs, as staff typed it: "party=A party=B".
func readSigners(typed string) ([]*corev1.AccountSigner, error) {
	var out []*corev1.AccountSigner
	for word := range strings.FieldsSeq(typed) {
		partyID, class, _ := strings.Cut(word, "=")
		if signingClasses[class] == 0 || partyID == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(`signers: %q: want "party=A" or "party=B"`, word))
		}
		out = append(out, &corev1.AccountSigner{PartyId: partyID, SigningClass: signingClasses[class]})
	}
	return out, nil
}
