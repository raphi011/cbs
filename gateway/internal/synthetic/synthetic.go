// Package synthetic is the synthetic-tenant check (ch. 10): a test tenant
// posts to one of its own accounts and waits for the event on a webhook,
// round after round. It catches the case where every signal is green and
// nothing posts: a round passes only if Core, the Ledger, the relay, the
// broker and the webhook sender all did their part.
//
// The check is a caller of Core's listener for services and a receiver of
// the tenant's webhooks, like a system of the tenant's own. Staff set it up
// once: an active account, and an endpoint at the check's address.
package synthetic

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/protobuf/encoding/protojson"

	corev1 "github.com/raphi011/cbs/api/gen/cbs/core/v1"
	"github.com/raphi011/cbs/api/gen/cbs/core/v1/corev1connect"
	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	"github.com/raphi011/cbs/gateway/internal/webhooks"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/tenant"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A round is a deposit and then a withdrawal of the same amount: each posts
// between the account and the entity's cash clearing account, and the
// balance is the same after a round as before it. The names are those of
// the posting rules of Core's bootstrap.
var typeCodes = []string{"DEPOSIT", "WITHDRAWAL"}

const (
	DefaultInterval = time.Minute
	DefaultTimeout  = 30 * time.Second
	// maxAge is how old a delivery's timestamp may be, and how far ahead.
	maxAge = 5 * time.Minute
)

type Config struct {
	Addr      string                          // where the receiver listens: the address of the tenant's endpoint
	Core      corev1connect.CoreServiceClient // Core's listener for services; it takes the tenant from the context
	TenantID  id.ID
	AccountID string            // an active account of the tenant, for the check alone
	Amount    string            // of each posting, in the asset's smallest unit
	Key       ed25519.PublicKey // of the key that signs the deliveries
	Clock     clock.Clock
	Interval  time.Duration // from the start of a round to the start of the next
	Timeout   time.Duration // how long a posting's event may take to arrive
	// Rounds ends the check after that many rounds, with an error if one
	// failed. 0: until the context ends.
	Rounds int
}

type check struct {
	cfg Config

	mu      sync.Mutex
	seen    map[string]bool // transaction ids of the events received in this round
	arrived chan struct{}   // poked on each of them
}

// Run serves the receiver and runs the rounds. The first round starts at
// once. gateway.synthetic.rounds counts them by outcome, ok or failed:
// alert on failed, and when there is no ok for a few intervals.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Core == nil || cfg.Clock == nil || cfg.AccountID == "" || cfg.Amount == "" || len(cfg.Key) != ed25519.PublicKeySize || cfg.Interval <= 0 || cfg.Timeout <= 0 || cfg.Rounds < 0 {
		return errors.New("synthetic: Core, a clock, the account, the amount and the key are needed, and an interval and a timeout greater than 0")
	}
	rounds, err := otel.Meter("github.com/raphi011/cbs/gateway").Int64Counter("gateway.synthetic.rounds",
		metric.WithDescription("Rounds of the synthetic-tenant check, by outcome: ok, or failed (a posting was refused, or its event did not arrive on the webhook in time)."))
	if err != nil {
		return err
	}
	c := &check{cfg: cfg, seen: map[string]bool{}, arrived: make(chan struct{}, 1)}
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: http.HandlerFunc(c.receive), ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	defer func() {
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(stop)
	}()

	ctx = tenant.With(ctx, cfg.TenantID)
	slog.InfoContext(ctx, "synthetic: checking", "addr", cfg.Addr, "tenant_id", cfg.TenantID, "account_id", cfg.AccountID, "interval", cfg.Interval.String())
	failed := 0
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for n := 1; ; n++ {
		started := cfg.Clock.Now()
		outcome := "ok"
		if err := c.round(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			outcome = "failed"
			failed++
			slog.ErrorContext(ctx, "synthetic: round failed", "error", err)
		} else {
			slog.InfoContext(ctx, "synthetic: round ok", "took", cfg.Clock.Now().Sub(started).Round(time.Millisecond).String())
		}
		rounds.Add(ctx, 1, metric.WithAttributes(attribute.String("tenant", cfg.TenantID.String()), attribute.String("outcome", outcome)))
		if n == cfg.Rounds {
			if failed > 0 {
				return fmt.Errorf("synthetic: %d of %d rounds failed", failed, n)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-served:
			return fmt.Errorf("synthetic: the receiver: %w", err)
		case <-ticker.C:
		}
	}
}

// round posts each type code and waits for the event of each transaction.
func (c *check) round(ctx context.Context) error {
	c.mu.Lock()
	clear(c.seen)
	c.mu.Unlock()
	for _, typeCode := range typeCodes {
		// A key of its own: a round never repeats a command of an earlier one.
		resp, err := c.cfg.Core.PostTransaction(ctx, connect.NewRequest(&corev1.PostTransactionRequest{
			Meta:     &corev1.CommandMeta{IdempotencyKey: "synthetic-" + id.New(c.cfg.Clock).String(), IssuedAt: timestamppb.New(c.cfg.Clock.Now())},
			TypeCode: typeCode, AccountId: c.cfg.AccountID, Amount: c.cfg.Amount,
		}))
		if err != nil {
			return fmt.Errorf("%s: %w", typeCode, err)
		}
		if resp.Msg.RejectionReason != "" {
			return fmt.Errorf("%s: rejected: %s", typeCode, resp.Msg.RejectionReason)
		}
		if err := c.await(ctx, resp.Msg.TransactionId); err != nil {
			return fmt.Errorf("%s: transaction %s: %w", typeCode, resp.Msg.TransactionId, err)
		}
	}
	return nil
}

// await returns when the event of the transaction has arrived. It may have
// arrived before Core answered.
func (c *check) await(ctx context.Context, transactionID string) error {
	timeout := time.NewTimer(c.cfg.Timeout)
	defer timeout.Stop()
	for {
		c.mu.Lock()
		seen := c.seen[transactionID]
		c.mu.Unlock()
		if seen {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout.C:
			return fmt.Errorf("no event on the webhook within %s", c.cfg.Timeout)
		case <-c.arrived:
		}
	}
}

// receive is the tenant's endpoint. It confirms every delivery that is
// signed and fresh, as the tenant's other events come here too, and notes
// the transactions that were posted.
func (c *check) receive(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "the body cannot be read", http.StatusBadRequest)
		return
	}
	if err := webhooks.Verify(c.cfg.Key, r.Header, body); err != nil {
		slog.WarnContext(r.Context(), "synthetic: delivery refused", "error", err)
		http.Error(w, "not signed by the platform's key", http.StatusUnauthorized)
		return
	}
	// The timestamp is signed: an old delivery that is sent again is refused.
	seconds, err := strconv.ParseInt(r.Header.Get(webhooks.HeaderTimestamp), 10, 64)
	if age := c.cfg.Clock.Now().Sub(time.Unix(seconds, 0)); err != nil || age > maxAge || age < -maxAge {
		slog.WarnContext(r.Context(), "synthetic: delivery refused: its timestamp is not of now", "timestamp", r.Header.Get(webhooks.HeaderTimestamp))
		http.Error(w, "the timestamp is not of now", http.StatusUnauthorized)
		return
	}
	var event eventsv1.Event
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &event); err != nil {
		http.Error(w, "not an event", http.StatusBadRequest)
		return
	}
	if posted := event.GetTransactionPosted(); posted != nil {
		c.mu.Lock()
		c.seen[posted.GetTransaction().GetTransactionId()] = true
		c.mu.Unlock()
		select {
		case c.arrived <- struct{}{}:
		default: // a poke is waiting already
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
