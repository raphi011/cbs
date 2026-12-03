// Package money holds amounts as integers in an asset's smallest unit.
package money

import (
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
)

// MaxDigits is the precision of the numeric(38,0) columns amounts are stored in.
const MaxDigits = 38

// Amount is a signed integer count of an asset's smallest unit. It carries no
// asset; the scale comes from the asset registry and is passed where a decimal
// form is read or written. The zero value is 0. Amounts are immutable.
type Amount struct {
	i *big.Int // nil is 0; never modified after construction
}

var (
	zero  = new(big.Int)
	limit = new(big.Int).Exp(big.NewInt(10), big.NewInt(MaxDigits), nil)
)

func (a Amount) big() *big.Int {
	if a.i == nil {
		return zero
	}
	return a.i
}

func fromBig(i *big.Int) (Amount, error) {
	if i.CmpAbs(limit) >= 0 {
		return Amount{}, fmt.Errorf("money: amount has more than %d digits", MaxDigits)
	}
	return Amount{i}, nil
}

func FromInt64(v int64) Amount { return Amount{big.NewInt(v)} }

// Parse reads the canonical integer form used in APIs and hashes:
// digits with an optional leading '-', no '+', no leading zeros, no "-0".
func Parse(s string) (Amount, error) {
	digits := strings.TrimPrefix(s, "-")
	if digits == "" || len(digits) > MaxDigits || (digits[0] == '0' && s != "0") {
		return Amount{}, fmt.Errorf("money: %q is not a canonical integer amount", s)
	}
	for _, c := range []byte(digits) {
		if c < '0' || c > '9' {
			return Amount{}, fmt.Errorf("money: %q is not a canonical integer amount", s)
		}
	}
	i, _ := new(big.Int).SetString(s, 10)
	return Amount{i}, nil
}

// ParseDecimal reads a decimal such as "12.34" for an asset with the given
// scale: ParseDecimal("12.34", 2) is 1234. It rejects more fractional digits
// than the scale instead of rounding.
func ParseDecimal(s string, scale int) (Amount, error) {
	bad := func() (Amount, error) {
		return Amount{}, fmt.Errorf("money: %q is not a decimal amount with at most %d fractional digits", s, scale)
	}
	neg := strings.HasPrefix(s, "-")
	whole, frac, hasPoint := strings.Cut(strings.TrimPrefix(s, "-"), ".")
	if scale < 0 || whole == "" || (hasPoint && frac == "") || len(frac) > scale {
		return bad()
	}
	digits := whole + frac + strings.Repeat("0", scale-len(frac))
	for _, c := range []byte(digits) {
		if c < '0' || c > '9' {
			return bad()
		}
	}
	i, _ := new(big.Int).SetString(digits, 10)
	if neg {
		i.Neg(i)
	}
	return fromBig(i)
}

// String returns the canonical integer form that Parse reads.
func (a Amount) String() string { return a.big().String() }

// Format returns the decimal form with exactly scale fractional digits.
func (a Amount) Format(scale int) string {
	if scale <= 0 {
		return a.String()
	}
	digits := new(big.Int).Abs(a.big()).String()
	if len(digits) <= scale {
		digits = strings.Repeat("0", scale-len(digits)+1) + digits
	}
	out := digits[:len(digits)-scale] + "." + digits[len(digits)-scale:]
	if a.Sign() < 0 {
		return "-" + out
	}
	return out
}

func (a Amount) Add(b Amount) Amount { return Amount{new(big.Int).Add(a.big(), b.big())} }
func (a Amount) Sub(b Amount) Amount { return Amount{new(big.Int).Sub(a.big(), b.big())} }
func (a Amount) Neg() Amount         { return Amount{new(big.Int).Neg(a.big())} }
func (a Amount) Cmp(b Amount) int    { return a.big().Cmp(b.big()) }
func (a Amount) Equal(b Amount) bool { return a.Cmp(b) == 0 }
func (a Amount) Sign() int           { return a.big().Sign() }
func (a Amount) IsZero() bool        { return a.Sign() == 0 }

// BigInt returns a copy.
func (a Amount) BigInt() *big.Int { return new(big.Int).Set(a.big()) }

func (a Amount) MarshalText() ([]byte, error) { return []byte(a.String()), nil }

func (a *Amount) UnmarshalText(b []byte) (err error) {
	*a, err = Parse(string(b))
	return err
}

// NumericValue and ScanNumeric make pgx read and write an Amount as a numeric
// column. A nullable column is scanned into *Amount.
func (a Amount) NumericValue() (pgtype.Numeric, error) {
	return pgtype.Numeric{Int: a.BigInt(), Valid: true}, nil
}

func (a *Amount) ScanNumeric(v pgtype.Numeric) error {
	if !v.Valid {
		return errors.New("money: cannot scan NULL into Amount")
	}
	if v.NaN || v.InfinityModifier != pgtype.Finite {
		return errors.New("money: numeric is NaN or infinite")
	}
	i := new(big.Int)
	if v.Int != nil {
		i.Set(v.Int)
	}
	exp := big.NewInt(10)
	switch {
	case v.Exp > 0:
		i.Mul(i, exp.Exp(exp, big.NewInt(int64(v.Exp)), nil))
	case v.Exp < 0:
		var rem big.Int
		i.QuoRem(i, exp.Exp(exp, big.NewInt(int64(-v.Exp)), nil), &rem)
		if rem.Sign() != 0 {
			return errors.New("money: numeric has a fractional part")
		}
	}
	*a = Amount{i}
	return nil
}
