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
