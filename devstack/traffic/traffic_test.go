package traffic

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	gatewayv1 "github.com/raphi011/cbs/api/gen/cbs/gateway/v1"
	"github.com/raphi011/cbs/api/gen/cbs/gateway/v1/gatewayv1connect"
)

// population is one customer of each persona, by name.
func population() ([]Customer, map[string]string) {
	var customers []Customer
	identifier := map[string]string{}
	for i, p := range Personas {
		identifier[p.Name] = fmt.Sprintf("AT00%d", i)
		customers = append(customers, Customer{Persona: p, Identifier: identifier[p.Name]})
	}
	return customers, identifier
}

// The same seed gives the same actions, whichever days were asked for
// before, and a customer added at the end changes nobody else's.
func TestActionsFromTheSeedAlone(t *testing.T) {
	customers, _ := population()
	want := Actions(7, customers, 12)
	Actions(7, customers, 3)
	if got := Actions(7, customers, 12); !reflect.DeepEqual(got, want) {
		t.Fatal("day 12 of seed 7 differs between two calls")
	}
	if reflect.DeepEqual(Actions(8, customers, 12), want) {
		t.Fatal("seeds 7 and 8 give the same day")
	}
	twins := []Customer{{Persona: Personas[1], Identifier: "A"}, {Persona: Personas[1], Identifier: "A"}}
	var days [2][]Move
	for _, a := range Actions(7, twins, 12) {
		if a.Kind == PayOut {
			n := a.Ref[len(a.Ref)-3] - '0' // trf-7-12-<customer>-<n>, fewer than ten moves each
			days[n] = append(days[n], Move{At: a.At, Amount: a.Amount.BigInt().Int64()})
		}
	}
	if len(days[0]) == 0 || reflect.DeepEqual(days[0], days[1]) {
		t.Fatalf("two customers of a persona have the same day: %v", days)
	}
	more := append(customers, Customer{Persona: Personas[1], Identifier: "AT99"})
	var others []Action
	newRefs := map[string]bool{}
	for _, a := range Actions(7, more, 12) {
		if a.Identifier == "AT99" {
			newRefs[a.Ref] = true
		}
	}
	for _, a := range Actions(7, more, 12) {
		if !newRefs[a.Ref] {
			others = append(others, a)
		}
	}
	if !reflect.DeepEqual(others, want) {
		t.Fatal("a customer added at the end changed the others' day")
	}
}

// What the rail and the Runner rely on, over a year: order, days that do
// not overlap, references used once, answers only to payments out, one
// settlement closing each day.
func TestActionsAreWellFormed(t *testing.T) {
	customers, _ := population()
	seen := map[string]bool{}
	out := map[string]bool{}
	var last time.Duration
	for day := range 360 {
		actions := Actions(1, customers, day)
		for i, a := range actions {
			if a.At < last || a.At < time.Duration(day)*Day || a.At >= time.Duration(day+1)*Day {
				t.Fatalf("day %d: %s %s at %v, after %v", day, a.Kind, a.Ref, a.At, last)
			}
			last = a.At
			switch a.Kind {
			case PayIn, PayOut:
				if seen[a.Ref] || a.Amount.Sign() <= 0 || a.Identifier == "" || a.Counterparty == "" {
					t.Fatalf("day %d: %+v", day, a)
				}
				seen[a.Ref], out[a.Ref] = true, a.Kind == PayOut
			case Accept, Reject, Return:
				if !out[a.Ref] {
					t.Fatalf("day %d: %s answers %s, which is no payment out before it", day, a.Kind, a.Ref)
				}
			case Settle:
				if i != len(actions)-1 || seen[a.Ref] {
					t.Fatalf("day %d: settlement %s at place %d of %d", day, a.Ref, i, len(actions))
				}
				seen[a.Ref] = true
			default:
				t.Fatalf("day %d: kind %q", day, a.Kind)
			}
		}
	}
}

// Each persona behaves as its name says, over a year.
func TestPersonas(t *testing.T) {
	customers, identifier := population()
	type sums struct {
		in, out      int64
		moves, days  int
		sanctioned   int
		quietDays    int
		largestIn    int64
		outWithoutIn int // days with a payment out and none in
	}
	by := map[string]*sums{}
	for _, id := range identifier {
		by[id] = &sums{}
	}
	const days = 360
	for day := range days {
		today := map[string][2]int64{}
		for _, a := range Actions(3, customers, day) {
			if a.Kind != PayIn && a.Kind != PayOut {
				continue
			}
			s, v := by[a.Identifier], today[a.Identifier]
			amount := a.Amount.BigInt().Int64()
			s.moves++
			if a.Kind == PayIn {
				s.in += amount
				v[0] += amount
				s.largestIn = max(s.largestIn, amount)
				if a.Counterparty == Sanctioned {
					s.sanctioned++
				}
			} else {
				s.out += amount
				v[1] += amount
			}
			today[a.Identifier] = v
		}
		for id, s := range by {
			v, ok := today[id]
			if !ok {
				s.quietDays++
				continue
			}
			if s.days++; v[1] > 0 && v[0] == 0 {
				s.outWithoutIn++
			}
			if id == identifier["mule"] && (v[1] > v[0] || v[1] < v[0]*9/10) {
				t.Errorf("mule, day %d: %d in and %d out, want nearly all of it out", day, v[0], v[1])
			}
		}
	}
	if s := by[identifier["salaried"]]; s.in <= s.out || s.in != 12*2800_00 {
		t.Errorf("salaried: %d in, %d out, want twelve salaries and less spent", s.in, s.out)
	}
	if s := by[identifier["daily"]]; s.quietDays != 0 {
		t.Errorf("daily: %d days without a payment", s.quietDays)
	}
	if s := by[identifier["dormant"]]; s.moves == 0 || s.moves > 20 {
		t.Errorf("dormant: %d payments in a year", s.moves)
	}
	if s := by[identifier["overdrawn"]]; s.out <= s.in+12*Personas[3].OverdraftLimit || Personas[3].OverdraftLimit == 0 {
		t.Errorf("overdrawn: %d in, %d out, want more spent than salary and limit allow", s.in, s.out)
	}
	// 12 months of two wages and a rent, and a supplier's invoice a week.
	if s := by[identifier["shop"]]; !Personas[5].Legal || s.quietDays > 52 || s.out < 12*(2*2100_00+1800_00)+51*1500_00 || s.in < 300*400_00 {
		t.Errorf("shop: %+v", *s)
	}
	if s := by[identifier["mule"]]; s.days < 15 || s.days > 70 || s.sanctioned == 0 || s.largestIn >= 10_000_00 || s.outWithoutIn != 0 {
		t.Errorf("mule: %+v", *s)
	}
}

// rail records what the Runner sends.
type rail struct {
	gatewayv1connect.SimRailServiceClient
	mu   sync.Mutex
	got  []string
	fail string // the reference the rail refuses
}

func (r *rail) record(kind Kind, ref, identifier, amount string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, fmt.Sprint(kind, ref, identifier, amount))
	if ref == r.fail {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("refused"))
	}
	return nil
}

func (r *rail) SendPayment(_ context.Context, req *connect.Request[gatewayv1.SendPaymentRequest]) (*connect.Response[gatewayv1.SendPaymentResponse], error) {
	m := req.Msg
	return connect.NewResponse(&gatewayv1.SendPaymentResponse{}), r.record(PayOut, m.Ref, m.Identifier, m.Amount)
}

func (r *rail) Deliver(_ context.Context, req *connect.Request[gatewayv1.DeliverRequest]) (*connect.Response[gatewayv1.DeliverResponse], error) {
	var err error
	switch k := req.Msg.Messages[0].Kind.(type) {
	case *gatewayv1.RailMessage_PaymentIn:
		err = r.record(PayIn, k.PaymentIn.Ref, k.PaymentIn.Identifier, k.PaymentIn.Amount)
	case *gatewayv1.RailMessage_Accept:
		err = r.record(Accept, k.Accept.Ref, "", "")
	case *gatewayv1.RailMessage_Reject:
		err = r.record(Reject, k.Reject.Ref, "", "")
	case *gatewayv1.RailMessage_Return:
		err = r.record(Return, k.Return.Ref, "", "")
	case *gatewayv1.RailMessage_Settle:
		err = r.record(Settle, k.Settle.Cycle, "", "")
	}
	return connect.NewResponse(&gatewayv1.DeliverResponse{}), err
}

// The Runner sends each action of the seed's days to the rail in order,
// counts what the rail refused, and sends nothing after Stop.
func TestRunner(t *testing.T) {
	customers, _ := population()
	var want []string
	for day := range 2 {
		for _, a := range Actions(5, customers, day) {
			amount := ""
			if a.Identifier != "" {
				amount = a.Amount.String()
			}
			want = append(want, fmt.Sprint(a.Kind, a.Ref, a.Identifier, amount))
		}
	}
	fake := &rail{fail: Actions(5, customers, 0)[0].Ref}
	r := NewRunner(fake, customers)
	var waited []time.Duration // by the Runner's goroutine alone, read after Stop
	r.after = func(d time.Duration) <-chan time.Time {
		waited = append(waited, d)
		return time.After(0)
	}
	if err := r.Start(5, 0); err == nil {
		t.Fatal("a day of no length was taken")
	}
	if err := r.Start(5, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := r.Start(5, 50*time.Millisecond); err == nil {
		t.Fatal("started twice")
	}
	for deadline := time.Now().Add(10 * time.Second); r.Status().Day < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("still at %+v", r.Status())
		}
	}
	r.Stop()
	fake.mu.Lock()
	sent := len(fake.got)
	got := fake.got[:len(want)]
	fake.mu.Unlock()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the rail got\n%v\nwant\n%v", got, want)
	}
	// Two simulated days are waited for in two days' length: each wait is
	// the time since the action before.
	var total time.Duration
	for _, d := range waited[:len(want)] {
		total += d
	}
	if total < 50*time.Millisecond || total > 100*time.Millisecond {
		t.Errorf("waited %v for two days of 50ms", total)
	}
	s := r.Status()
	if s.Running || s.Seed != 5 || s.Sent != sent || s.Failed == 0 || s.LastError == "" {
		t.Fatalf("status %+v after %d sent", s, sent)
	}
	time.Sleep(30 * time.Millisecond)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.got) != sent {
		t.Fatalf("%d sent after Stop", len(fake.got)-sent)
	}
}
