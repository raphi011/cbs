package identifiers

import "testing"

// The check digits are those of published IBANs, and an IBAN that is moved
// around as the standard says leaves the remainder 1.
func TestIBAN(t *testing.T) {
	for _, want := range []string{"GB82WEST12345698765432", "AT611904300234573201", "DE89370400440532013000", "NL91ABNA0417164300"} {
		if got := iban(want[:2], want[4:]); got != want {
			t.Errorf("iban(%s, %s) = %s, want %s", want[:2], want[4:], got, want)
		}
		if mod97(want[4:]+want[:4]) != 1 {
			t.Errorf("%s does not pass the check", want)
		}
	}
	// One digit changed, or two swapped, is noticed.
	for _, wrong := range []string{"AT611904300234573202", "AT611904300234573210"} {
		if mod97(wrong[4:]+wrong[:4]) == 1 {
			t.Errorf("%s passes the check", wrong)
		}
	}
}
