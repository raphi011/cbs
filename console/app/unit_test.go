package app

import "testing"

func TestUnit(t *testing.T) {
	eur, jpy, unknown := unit{"EUR", 2}, unit{"JPY", 0}, unit{}
	for _, c := range []struct {
		u            unit
		typed, units string // "" units: refused
		shown        string
	}{
		{eur, "331.23", "33123", "331.23 EUR"},
		{eur, "3", "300", "3.00 EUR"},
		{eur, "0.5", "50", "0.50 EUR"},
		{eur, "1.555", "", ""}, // refused, not rounded
		{eur, "1,5", "", ""},
		{eur, "", "", ""},
		{jpy, "500", "500", "500 JPY"},
		{jpy, "1.0", "", ""},
		{unknown, "5", "", ""},
	} {
		got, err := c.u.read("amount", c.typed)
		if (err != nil) != (c.units == "") || got != c.units {
			t.Errorf("%v reads %q as %q, %v", c.u, c.typed, got, err)
		} else if err == nil && c.u.withCode(got) != c.shown {
			t.Errorf("%v shows %s as %q", c.u, got, c.u.withCode(got))
		}
	}
	if got := eur.show("-274"); got != "-2.74" {
		t.Errorf("a negative balance: %q", got)
	}
	// An asset Core did not list is never shown as if it had a scale.
	if got := unknown.withCode("33123"); got != "33123 smallest units" {
		t.Errorf("an unknown asset: %q", got)
	}
}

// A signing rule is read as it is shown.
func TestSigningRuleText(t *testing.T) {
	eur := unit{"EUR", 2}
	for typed, shown := range map[string]string{
		"1 of A":                         "1 of A",
		" 1 of A up to 5000 ;2 of A B; ": "1 of A up to 5000.00 EUR; 2 of A B",
		"2 of B A up to 0.5; 3 of A":     "2 of B A up to 0.50 EUR; 3 of A",
		"":                               "",
		"1 of":                           "refused",
		"one of A":                       "refused",
		"1 A":                            "refused",
		"1 of C":                         "refused",
		"1 of A up 50":                   "refused",
		"1 of A up to":                   "refused",
		"1 of A up to 1.555":             "refused",
		"1 of A up to 50 EUR":            "refused",
	} {
		rule, err := eur.readRule(typed)
		if got := eur.rule(rule); (err != nil) != (shown == "refused") || err == nil && got != shown {
			t.Errorf("%q: %q, %v", typed, got, err)
		}
	}
	// Before an account is open its asset is not known: no amounts.
	if _, err := (unit{}).readRule("1 of A up to 50; 1 of A"); err == nil {
		t.Error("an amount without an asset was read")
	}
	if rule, err := (unit{}).readRule("1 of A; 2 of A B"); err != nil || len(rule) != 2 {
		t.Errorf("a rule without amounts and without an asset: %v, %v", rule, err)
	}
	signers, err := readSigners(" director=A  cfo=B ")
	if err != nil || len(signers) != 2 || signers[1].PartyId != "cfo" || className(signers[1].SigningClass) != "B" {
		t.Errorf("signers: %v, %v", signers, err)
	}
	for _, typed := range []string{"director", "director=C", "=A"} {
		if _, err := readSigners(typed); err == nil {
			t.Errorf("signers %q were read", typed)
		}
	}
}
