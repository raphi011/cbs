package traffic

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"connectrpc.com/connect"

	gatewayv1 "github.com/raphi011/cbs/api/gen/cbs/gateway/v1"
	"github.com/raphi011/cbs/api/gen/cbs/gateway/v1/gatewayv1connect"
)

// Status is what a Runner did so far.
type Status struct {
	Running   bool
	Seed      uint64
	Day       int // the simulated day under way
	Sent      int
	Failed    int // actions the rail did not take
	LastError string
}

// Runner sends the population's actions to the simulated rail, day after
// day, until stopped. It does not read what the bank made of them: a
// customer whose payment was refused goes on as the persona says.
type Runner struct {
	rail      gatewayv1connect.SimRailServiceClient // sets the tenant itself
	customers []Customer

	mu     sync.Mutex
	status Status
	stop   func()

	after func(time.Duration) <-chan time.Time // time.After; a test's own
}

func NewRunner(rail gatewayv1connect.SimRailServiceClient, customers []Customer) *Runner {
	return &Runner{rail: rail, customers: customers, after: time.After}
}

func (r *Runner) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// Start sends from day 0 of the seed, a simulated day in dayLength.
func (r *Runner) Start(seed uint64, dayLength time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case dayLength <= 0:
		return errors.New("traffic: a day must take longer than nothing")
	case len(r.customers) == 0:
		return errors.New("traffic: no customers")
	case r.status.Running:
		return errors.New("traffic: running already")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r.status = Status{Running: true, Seed: seed}
	r.stop = func() {
		cancel()
		<-done
	}
	go func() {
		defer close(done)
		r.run(ctx, seed, dayLength)
	}()
	return nil
}

// Stop ends the run and returns once nothing more is sent.
func (r *Runner) Stop() {
	r.mu.Lock()
	stop := r.stop
	r.stop = nil
	r.mu.Unlock()
	if stop == nil {
		return
	}
	stop()
	r.mu.Lock()
	r.status.Running = false
	r.mu.Unlock()
}

func (r *Runner) run(ctx context.Context, seed uint64, dayLength time.Duration) {
	var at time.Duration
	for day := 0; ; day++ {
		r.mu.Lock()
		r.status.Day = day
		r.mu.Unlock()
		for _, a := range Actions(seed, r.customers, day) {
			// Waits add up, so a slow rail stretches the day instead of bunching it.
			wait := time.Duration(float64(a.At-at) / float64(Day) * float64(dayLength))
			at = a.At
			select {
			case <-ctx.Done():
				return
			case <-r.after(wait):
			}
			err := r.send(ctx, a)
			r.mu.Lock()
			// An error of a send that Stop cut is not the rail's.
			if r.status.Sent++; err != nil && ctx.Err() == nil {
				r.status.Failed++
				r.status.LastError = fmt.Sprintf("%s %s: %v", a.Kind, a.Ref, err)
			}
			r.mu.Unlock()
		}
	}
}

func (r *Runner) send(ctx context.Context, a Action) error {
	m := &gatewayv1.RailMessage{}
	switch a.Kind {
	case PayOut:
		_, err := r.rail.SendPayment(ctx, connect.NewRequest(&gatewayv1.SendPaymentRequest{
			Ref: a.Ref, Identifier: a.Identifier, Amount: a.Amount.String(), CounterpartyName: a.Counterparty, ReferenceText: a.Text,
		}))
		return err
	case PayIn:
		m.Kind = &gatewayv1.RailMessage_PaymentIn{PaymentIn: &gatewayv1.PaymentIn{
			Ref: a.Ref, Identifier: a.Identifier, Amount: a.Amount.String(), CounterpartyName: a.Counterparty, ReferenceText: a.Text,
		}}
	case Accept:
		m.Kind = &gatewayv1.RailMessage_Accept{Accept: &gatewayv1.PaymentAnswer{Ref: a.Ref}}
	case Reject:
		m.Kind = &gatewayv1.RailMessage_Reject{Reject: &gatewayv1.PaymentAnswer{Ref: a.Ref}}
	case Return:
		m.Kind = &gatewayv1.RailMessage_Return{Return: &gatewayv1.PaymentAnswer{Ref: a.Ref}}
	case Settle:
		m.Kind = &gatewayv1.RailMessage_Settle{Settle: &gatewayv1.Settle{Cycle: a.Ref}}
	default:
		return fmt.Errorf("traffic: no driver for %q", a.Kind)
	}
	_, err := r.rail.Deliver(ctx, connect.NewRequest(&gatewayv1.DeliverRequest{Messages: []*gatewayv1.RailMessage{m}}))
	return err
}
