// Package fraud is a pre-commit hook that scores a payment out by rules over
// the account's own postings, and the consumer that keeps those postings.
//
// The hook is asked about one command and has milliseconds; the rules need
// what the account did before. So the consumer copies every posting from the
// tenant's restricted topic into the Gateway's database, and the hook reads
// the account's newest ones with one query.
//
// The features lag: a posting counts once its event was read, not once it
// was booked, and a hold that is not captured yet counts nowhere.
package fraud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/raphi011/cbs/api/gen/cbs/events/v1"
	portsv1 "github.com/raphi011/cbs/api/gen/cbs/ports/v1"
	"github.com/raphi011/cbs/gateway/internal/fraud/store"
	"github.com/raphi011/cbs/gateway/internal/relay"
	"github.com/raphi011/cbs/platform/clock"
	"github.com/raphi011/cbs/platform/id"
	"github.com/raphi011/cbs/platform/money"
	"github.com/raphi011/cbs/platform/tenant"
)

// The rule set. Its name goes into every decision's reference: a change of
// a rule or a number below is a new name, so a decision says what made it.
const (
	RuleSet = "rules-v1"
	vetoAt  = 70 // a score from here on is a veto
	history = 200

	// PassThrough: the account's credits since its last debit came from at
	// least passThroughSenders names, and the payment takes at least
	// passThroughPct percent of them out again. What a money mule does.
	// shortcut: "since the last debit" stands for a time window, because
	// devstack/traffic books a simulated day within seconds of wall time
	// (G201); a window on booked_at when the traffic has a clock of its own.
	PassThrough        = "pass_through"
	passThroughSenders = 3
	passThroughPct     = 80
	passThroughPoints  = 70

	// UnusualAmount: more than unusualTimes the median of the account's
	// debits, once it has unusualDebits of them.
	UnusualAmount = "unusual_amount"
	unusualDebits = 5
	unusualTimes  = 5
	unusualPoints = 40

	DefaultGroup = "cbs-gateway-fraud"
	// restrictedTopics are the topics with the personal fields, of every
	// tenant: the counterparty's name is one.
	restrictedTopics = `^cbs\.[0-9a-f-]+\.events\.restricted$`
)

type Config struct {
	Clock clock.Clock
	// Types are the type codes the scorer decides on: the ones that take
	// money out of a customer's account. The request does not say which way
	// the money goes. Any other type code is allowed unscored.
	Types []string
	// Shadow scores and records, and allows whatever the score.
	Shadow bool
}

type Scorer struct {
	cfg    Config
	router *tenant.Router
}

func New(pool *pgxpool.Pool, cfg Config) *Scorer {
	return &Scorer{cfg: cfg, router: &tenant.Router{Default: pool}}
}

// score is the rules: the points of a payment of amount out of an account
// with these postings, newest first, and the rules that gave them.
func score(amount money.Amount, postings []store.RecentPostingsRow) (points int, reasons []string) {
	times := func(a money.Amount, n int64) *big.Int { return new(big.Int).Mul(a.BigInt(), big.NewInt(n)) }

	credits := money.FromInt64(0)
	senders := map[string]bool{}
	var debits []money.Amount
	sinceLastDebit := true
	for _, p := range postings {
		if p.Direction == "debit" {
			sinceLastDebit = false
			debits = append(debits, p.Amount)
		} else if sinceLastDebit {
			credits = credits.Add(p.Amount)
			if p.Counterparty != "" {
				senders[p.Counterparty] = true
			}
		}
	}
	if len(senders) >= passThroughSenders && times(amount, 100).Cmp(times(credits, passThroughPct)) >= 0 {
		points += passThroughPoints
		reasons = append(reasons, PassThrough)
	}
	if len(debits) >= unusualDebits {
		slices.SortFunc(debits, money.Amount.Cmp)
		if amount.BigInt().Cmp(times(debits[len(debits)/2], unusualTimes)) > 0 {
			points += unusualPoints
			reasons = append(reasons, UnusualAmount)
		}
	}
	return min(points, 100), reasons
}

// Hook decides on one command. The first answer to a decision key is stored
// and is the answer to every later ask.
func (s *Scorer) Hook(ctx context.Context, tenantID id.ID, req *portsv1.PreCommitRequest) (*portsv1.PreCommitResponse, error) {
	if !slices.Contains(s.cfg.Types, req.GetTypeCode()) {
		return &portsv1.PreCommitResponse{Verdict: portsv1.Verdict_VERDICT_ALLOW}, nil
	}
	amount, err := money.Parse(req.GetAmount())
	if err != nil || amount.Sign() <= 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("amount: must be an integer greater than 0"))
	}
	accountID, err := id.Parse(req.GetAccountId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("account_id: %w", err))
	}
	var d store.FraudDecision
	err = s.router.InTx(tenant.With(ctx, tenantID), func(tx pgx.Tx) error {
		q := store.New(tx)
		postings, err := q.RecentPostings(ctx, store.RecentPostingsParams{TenantID: tenantID, AccountID: accountID, Limit: history})
		if err != nil {
			return err
		}
		points, reasons := score(amount, postings)
		reference := fmt.Sprintf("%s:score=%d", RuleSet, points)
		if s.cfg.Shadow {
			reference += ":shadow"
		}
		// Two asks at once: one row is stored, and both read that one.
		if err := q.InsertDecision(ctx, store.InsertDecisionParams{
			TenantID: tenantID, DecisionKey: req.GetDecisionKey(), AccountID: accountID,
			Score: int32(points), Reasons: strings.Join(reasons, ","), Vetoed: points >= vetoAt && !s.cfg.Shadow,
			Reference: reference, DecidedAt: pgtype.Timestamptz{Time: s.cfg.Clock.Now(), Valid: true},
		}); err != nil {
			return err
		}
		d, err = q.GetDecision(ctx, store.GetDecisionParams{TenantID: tenantID, DecisionKey: req.GetDecisionKey()})
		return err
	})
	if err != nil {
		return nil, err
	}
	if d.Vetoed {
		return &portsv1.PreCommitResponse{Verdict: portsv1.Verdict_VERDICT_VETO, Reason: d.Reasons, Reference: d.Reference}, nil
	}
	return &portsv1.PreCommitResponse{Verdict: portsv1.Verdict_VERDICT_ALLOW, Reference: d.Reference}, nil
}

// Run keeps the accounts and their postings by the events of every tenant
// until ctx ends. An event is read at least once; its rows are written once.
func (s *Scorer) Run(ctx context.Context, brokers []string, group string, metadataInterval time.Duration) error {
	kafka, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ConsumerGroup(group),
		kgo.ConsumeRegex(), kgo.ConsumeTopics(restrictedTopics),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		// An offset is committed once its event's rows are.
		kgo.DisableAutoCommit(),
		kgo.MetadataMaxAge(metadataInterval), kgo.MetadataMinAge(metadataInterval),
	)
	if err != nil {
		return err
	}
	defer kafka.Close()
	for {
		fetches := kafka.PollFetches(ctx)
		if ctx.Err() != nil {
			return nil
		}
		fetches.EachError(func(topic string, partition int32, err error) {
			slog.WarnContext(ctx, "fraud: read the topic", "topic", topic, "partition", partition, "error", err)
		})
		var failed error
		fetches.EachRecord(func(r *kgo.Record) {
			if failed == nil {
				failed = s.receive(ctx, r)
			}
		})
		if failed != nil {
			if ctx.Err() != nil {
				return nil
			}
			return failed
		}
		if err := kafka.CommitUncommittedOffsets(ctx); err != nil && ctx.Err() == nil {
			// Read again after a restart: the rows are there already.
			slog.WarnContext(ctx, "fraud: commit the offsets", "error", err)
		}
	}
}

// receive writes what one event says. An event that cannot be read is
// skipped: it would stop the consumer for good.
func (s *Scorer) receive(ctx context.Context, r *kgo.Record) error {
	var e eventsv1.Event
	if proto.Unmarshal(r.Value, &e) != nil {
		return nil
	}
	skip := func(why string) error {
		slog.WarnContext(ctx, "fraud: skipped an event", "topic", r.Topic, "partition", r.Partition, "offset", r.Offset, "reason", why)
		return nil
	}
	tenantID, err := id.Parse(e.TenantId)
	if err != nil {
		return skip("no tenant")
	}
	// The topic is the tenant's: an event does not write another's rows.
	if _, restricted := relay.Topics(e.TenantId); r.Topic != restricted {
		return skip("not an event of its topic")
	}
	var write func(q *store.Queries) error
	switch p := e.Payload.(type) {
	case *eventsv1.Event_AccountOpened:
		accountID, err1 := id.Parse(p.AccountOpened.AccountId)
		ledgerID, err2 := id.Parse(p.AccountOpened.LedgerAccountId)
		if err1 != nil || err2 != nil {
			return skip("account.opened without its ids")
		}
		write = func(q *store.Queries) error {
			return q.InsertAccount(ctx, store.InsertAccountParams{TenantID: tenantID, AccountID: accountID, LedgerAccountID: ledgerID})
		}
	case *eventsv1.Event_TransactionPosted:
		t := p.TransactionPosted.GetTransaction()
		ledgerID, err := id.Parse(p.TransactionPosted.AccountId)
		if err != nil || t.GetBookedAt() == nil {
			return skip("transaction.posted without its account or time")
		}
		counterparty := ""
		// counterparty_name: the Ledger's metadata field, which Core fills.
		if name := strings.ToUpper(strings.TrimSpace(t.PersonalMetadata["counterparty_name"])); name != "" {
			sum := sha256.Sum256([]byte(name))
			counterparty = hex.EncodeToString(sum[:])
		}
		var rows []store.InsertPostingParams
		// The other accounts' postings come with their own events.
		for _, posting := range t.Postings {
			if posting.AccountId != p.TransactionPosted.AccountId {
				continue
			}
			amount, err := money.Parse(posting.Amount)
			if err != nil || amount.Sign() <= 0 || (posting.Direction != "debit" && posting.Direction != "credit") {
				return skip("a posting without its amount or direction")
			}
			rows = append(rows, store.InsertPostingParams{
				TenantID: tenantID, LedgerAccountID: ledgerID, Seq: posting.Seq, Direction: posting.Direction, Amount: amount,
				Counterparty: counterparty, BookedAt: pgtype.Timestamptz{Time: t.BookedAt.AsTime(), Valid: true},
			})
		}
		write = func(q *store.Queries) error {
			for _, row := range rows {
				if err := q.InsertPosting(ctx, row); err != nil {
					return err
				}
			}
			return nil
		}
	default:
		return nil
	}
	// shortcut: a transaction per event; one per fetch and tenant when the
	// consumer falls behind the relay.
	return s.router.InTx(tenant.With(ctx, tenantID), func(tx pgx.Tx) error { return write(store.New(tx)) })
}
