package money

import (
	"math/big"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

func mustParse(t *testing.T, s string) Amount {
	t.Helper()
	a, err := Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestParse(t *testing.T) {
	max := strings.Repeat("9", MaxDigits)
	for _, s := range []string{"0", "1", "-1", "1234567890123456789012345678", max, "-" + max} {
		if got := mustParse(t, s).String(); got != s {
			t.Errorf("Parse(%q).String() = %q", s, got)
		}
	}
	for _, s := range []string{"", "-", "+1", "01", "-0", "00", "1.0", "1e3", " 1", "1 ", "0x10", "1_000", "١", max + "0"} {
		if a, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) = %s, want error", s, a)
		}
	}
}

func TestParseDecimalAndFormat(t *testing.T) {
	for _, c := range []struct {
		in    string
		scale int
		units string
		out   string
	}{
		{"12.34", 2, "1234", "12.34"},
		{"12.3", 2, "1230", "12.30"},
		{"12", 2, "1200", "12.00"},
		{"0.05", 2, "5", "0.05"},
		{"-0.05", 2, "-5", "-0.05"},
		{"100", 0, "100", "100"},
		{"0.000000000000000001", 18, "1", "0.000000000000000001"},
		{"0", 2, "0", "0.00"},
		{"007.10", 2, "710", "7.10"},
	} {
		a, err := ParseDecimal(c.in, c.scale)
		if err != nil {
			t.Errorf("ParseDecimal(%q, %d): %v", c.in, c.scale, err)
			continue
		}
		if a.String() != c.units || a.Format(c.scale) != c.out {
			t.Errorf("ParseDecimal(%q, %d) = %s, formats as %s", c.in, c.scale, a, a.Format(c.scale))
		}
	}
	for _, c := range []struct {
		in    string
		scale int
	}{{"12.345", 2}, {"1.", 2}, {".5", 2}, {"", 2}, {"1.0", 0}, {"1,5", 2}, {"--1", 2}, {"+1", 2}, {"1.-5", 2}, {"1", -1}, {strings.Repeat("9", 37) + ".00", 2}} {
		if a, err := ParseDecimal(c.in, c.scale); err == nil {
			t.Errorf("ParseDecimal(%q, %d) = %s, want error", c.in, c.scale, a)
		}
	}
}

func TestArithmeticDoesNotMutate(t *testing.T) {
	a, b := FromInt64(100), FromInt64(30)
	if got := a.Sub(b).Add(b).Neg(); got.String() != "-100" {
		t.Fatalf("got %s", got)
	}
	if a.String() != "100" || b.String() != "30" {
		t.Fatalf("operands changed: %s, %s", a, b)
	}
	a.BigInt().SetInt64(7)
	if a.String() != "100" {
		t.Fatal("BigInt exposes the internal value")
	}
	var z Amount
	if !z.IsZero() || z.String() != "0" || !z.Add(a).Equal(a) || z.Cmp(a) != -1 || a.Sign() != 1 {
		t.Fatal("zero value misbehaves")
	}
}

func TestNumeric(t *testing.T) {
	var a Amount
	for _, c := range []struct {
		n    pgtype.Numeric
		want string
	}{
		{pgtype.Numeric{Int: big.NewInt(12), Exp: 2, Valid: true}, "1200"},
		{pgtype.Numeric{Int: big.NewInt(-1200), Exp: -2, Valid: true}, "-12"},
		{pgtype.Numeric{Int: big.NewInt(0), Valid: true}, "0"},
	} {
		if err := a.ScanNumeric(c.n); err != nil || a.String() != c.want {
			t.Errorf("ScanNumeric(%v) = %s, %v", c.n, a, err)
		}
	}
	for _, n := range []pgtype.Numeric{
		{},
		{NaN: true, Valid: true},
		{InfinityModifier: pgtype.Infinity, Valid: true},
		{Int: big.NewInt(125), Exp: -2, Valid: true},
	} {
		if err := a.ScanNumeric(n); err == nil {
			t.Errorf("ScanNumeric(%v) succeeded", n)
		}
	}
	n, _ := mustParse(t, "-42").NumericValue()
	if !n.Valid || n.Int.String() != "-42" || n.Exp != 0 {
		t.Fatalf("NumericValue = %v", n)
	}
}
