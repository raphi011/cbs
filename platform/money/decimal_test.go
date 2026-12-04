package money

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// What ParseDecimal makes of each input at each scale, and how Format writes
// it back: zero, negative amounts, amounts below one whole unit, and the
// inputs it refuses.
func TestDecimalGolden(t *testing.T) {
	max := strings.Repeat("9", MaxDigits)
	inputs := []string{
		"0", "-0", "0.0", "1", "-1", "12.34", "-12.34", "12.3", "0.05", "-0.05", "0.001", "-0.001", "007.10",
		"0.00000001", "-0.00000001", "0.000000000000000001", "-0.000000000000000001", "0.0000000000000000001",
		"1234567890.123456789012345678", max, "-" + max, max + "0", max[:20] + "." + max[20:], max + ".0",
		"", "-", ".", "1.", ".5", "-.5", "+1", "--1", "1.-5", "1,5", "1e3", " 1", "1 ", "1_000", "1.2.3", "١",
	}
	var out strings.Builder
	out.WriteString("# scale | input -> smallest units | formatted, or refused\n")
	for _, scale := range []int{0, 2, 3, 8, 18} {
		for _, in := range inputs {
			a, err := ParseDecimal(in, scale)
			if err != nil {
				fmt.Fprintf(&out, "%d | %q -> refused\n", scale, in)
				continue
			}
			fmt.Fprintf(&out, "%d | %q -> %s | %s\n", scale, in, a, a.Format(scale))
		}
	}
	const name = "testdata/decimal.golden"
	got := out.String()
	if *update {
		if err := os.WriteFile(name, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(name)
	if err != nil || string(want) != got {
		t.Errorf("%s differs (%v); -update rewrites it. Got:\n%s", name, err, got)
	}
}

// drawAmount is any amount a numeric(38,0) column holds.
func drawAmount(t *rapid.T) Amount {
	s := rapid.StringMatching(`0|-?[1-9][0-9]{0,37}`).Draw(t, "amount")
	a, err := Parse(s)
	if err != nil || a.String() != s {
		t.Fatalf("Parse(%q) = %s, %v", s, a, err)
	}
	return a
}

// Parse reads back what String writes.
func TestPropParseString(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a := drawAmount(t)
		if b, err := Parse(a.String()); err != nil || !b.Equal(a) {
			t.Fatalf("Parse(%q) = %s, %v", a.String(), b, err)
		}
	})
}

// ParseDecimal reads back what Format writes, at every scale.
func TestPropParseDecimalFormat(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a, scale := drawAmount(t), rapid.IntRange(0, MaxDigits).Draw(t, "scale")
		if b, err := ParseDecimal(a.Format(scale), scale); err != nil || !b.Equal(a) {
			t.Fatalf("ParseDecimal(%q, %d) = %s, %v; want %s", a.Format(scale), scale, b, err, a)
		}
	})
}

// A decimal with more places than the scale is refused, never rounded: zeros
// too.
func TestPropExcessPlacesRefused(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		scale := rapid.IntRange(0, MaxDigits).Draw(t, "scale")
		places := scale + rapid.IntRange(1, 5).Draw(t, "excess")
		in := rapid.StringMatching(`-?[0-9]{1,10}`).Draw(t, "whole") + "." + rapid.StringMatching(fmt.Sprintf(`[0-9]{%d}`, places)).Draw(t, "fraction")
		if a, err := ParseDecimal(in, scale); err == nil {
			t.Fatalf("ParseDecimal(%q, %d) = %s, want an error", in, scale, a)
		}
	})
}
