// Package scheduler runs Core's background work as River jobs, in Core's
// database. River decides when a worker wakes, by the wall clock; what a
// worker then does is decided by the service's own clock.
//
// Two periodic jobs span the tenants: the intent recovery, and a dispatch
// that asks which days and closures are due and inserts one job for each.
// Those belong to one tenant. One that keeps failing is discarded, which is
// the failed-job queue, until staff retry it; while it is there the dispatch
// does not insert it again.
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivertype"

	"github.com/raphi011/cbs/platform/id"
)

// CloseDay closes one business date of one calendar.
type CloseDay struct {
	TenantID     string `json:"tenant_id"`
	CalendarID   string `json:"calendar_id"`
	BusinessDate string `json:"business_date"`
}

// CompleteClosure closes an account that is closing, if it can be closed.
type CompleteClosure struct {
	TenantID  string `json:"tenant_id"`
	AccountID string `json:"account_id"`
}

// ChargeFee does the next step of an account's fee.
type ChargeFee struct {
	TenantID  string `json:"tenant_id"`
	AccountID string `json:"account_id"`
}

// OpenInternalAccounts opens the internal accounts a tenant's entities lack.
type OpenInternalAccounts struct {
	TenantID string `json:"tenant_id"`
}

type (
	recoverIntents struct{}
	dispatch       struct{}
)

func (CloseDay) Kind() string             { return "close_day" }
func (CompleteClosure) Kind() string      { return "complete_closure" }
func (ChargeFee) Kind() string            { return "charge_fee" }
func (OpenInternalAccounts) Kind() string { return "open_internal_accounts" }
func (recoverIntents) Kind() string       { return "recover_intents" }
func (dispatch) Kind() string             { return "dispatch" }

// One job per calendar and date, per account or per tenant, at a time. A discarded one
// counts: it waits for staff. A completed one does not.
var perItem = river.InsertOpts{UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
	rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateScheduled,
	rivertype.JobStateRetryable, rivertype.JobStateDiscarded,
}}}

func (CloseDay) InsertOpts() river.InsertOpts             { return perItem }
func (CompleteClosure) InsertOpts() river.InsertOpts      { return perItem }
func (ChargeFee) InsertOpts() river.InsertOpts            { return perItem }
func (OpenInternalAccounts) InsertOpts() river.InsertOpts { return perItem }

// A pass that fails is not repeated: the next one is.
var perPass = river.InsertOpts{MaxAttempts: 1}

func (recoverIntents) InsertOpts() river.InsertOpts { return perPass }
func (dispatch) InsertOpts() river.InsertOpts       { return perPass }

// Work is what the jobs do. Every method can be repeated.
type Work interface {
	// RecoverIntents is one pass of the intent recovery over all tenants.
	RecoverIntents(ctx context.Context) error
	// Due lists what is to do now, over all tenants.
	Due(ctx context.Context) ([]CloseDay, []ChargeFee, []CompleteClosure, []OpenInternalAccounts, error)
	InternalAccounts(ctx context.Context, job OpenInternalAccounts) error
	CloseDay(ctx context.Context, job CloseDay) error
	// key is the idempotency key of the job's command: the same on a retry.
	Closure(ctx context.Context, job CompleteClosure, key string) error
	// key is new with every attempt: a retry decides again.
	Fee(ctx context.Context, job ChargeFee, key string) error
}

type Config struct {
	RecoveryInterval time.Duration // between passes of the intent recovery
	DispatchInterval time.Duration // between looks at what is due
	JobAttempts      int           // tries of a job of one tenant before it is discarded
}

// Start runs the jobs until stop is called, which waits for the ones under way.
func Start(ctx context.Context, pool *pgxpool.Pool, work Work, cfg Config) (stop func(context.Context) error, err error) {
	workers := river.NewWorkers()
	river.AddWorker(workers, river.WorkFunc(func(ctx context.Context, _ *river.Job[recoverIntents]) error {
		return logged(ctx, "intent recovery", work.RecoverIntents(ctx))
	}))
	river.AddWorker(workers, river.WorkFunc(func(ctx context.Context, _ *river.Job[dispatch]) error {
		closes, charges, closures, openings, err := work.Due(ctx)
		var jobs []river.InsertManyParams
		for _, c := range closes {
			jobs = append(jobs, river.InsertManyParams{Args: c})
		}
		for _, c := range charges {
			jobs = append(jobs, river.InsertManyParams{Args: c})
		}
		for _, c := range closures {
			jobs = append(jobs, river.InsertManyParams{Args: c})
		}
		for _, o := range openings {
			jobs = append(jobs, river.InsertManyParams{Args: o})
		}
		if len(jobs) > 0 {
			_, insertErr := river.ClientFromContext[pgx.Tx](ctx).InsertMany(ctx, jobs)
			err = errors.Join(err, insertErr)
		}
		return logged(ctx, "dispatch", err)
	}))
	river.AddWorker(workers, river.WorkFunc(func(ctx context.Context, job *river.Job[CloseDay]) error {
		return work.CloseDay(ctx, job.Args)
	}))
	river.AddWorker(workers, river.WorkFunc(func(ctx context.Context, job *river.Job[OpenInternalAccounts]) error {
		return work.InternalAccounts(ctx, job.Args)
	}))
	river.AddWorker(workers, river.WorkFunc(func(ctx context.Context, job *river.Job[CompleteClosure]) error {
		return work.Closure(ctx, job.Args, "scheduler:"+strconv.FormatInt(job.ID, 10))
	}))
	river.AddWorker(workers, river.WorkFunc(func(ctx context.Context, job *river.Job[ChargeFee]) error {
		return work.Fee(ctx, job.Args, "scheduler:"+strconv.FormatInt(job.ID, 10)+":"+strconv.Itoa(job.Attempt))
	}))
	every := func(interval time.Duration, args river.JobArgs) *river.PeriodicJob {
		return river.NewPeriodicJob(river.PeriodicInterval(interval),
			func() (river.JobArgs, *river.InsertOpts) { return args, nil }, nil)
	}
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues:       map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: 10}},
		Workers:      workers,
		PeriodicJobs: []*river.PeriodicJob{every(cfg.RecoveryInterval, recoverIntents{}), every(cfg.DispatchInterval, dispatch{})},
		MaxAttempts:  cfg.JobAttempts,
		Logger:       slog.Default(),
	})
	if err != nil {
		return nil, err
	}
	// Not the caller's context: cancelling it would cut the jobs under way.
	if err := client.Start(context.WithoutCancel(ctx)); err != nil {
		return nil, err
	}
	return client.Stop, nil
}

func logged(ctx context.Context, pass string, err error) error {
	if err != nil {
		slog.ErrorContext(ctx, "scheduler: "+pass, "error", err)
	}
	return err
}

// Queue reads and repairs the failed-job queue: the discarded jobs.
type Queue struct{ client *river.Client[pgx.Tx] }

func NewQueue(pool *pgxpool.Pool) (*Queue, error) {
	client, err := river.NewClient(riverpgxv5.New(pool), &river.Config{Logger: slog.Default()})
	return &Queue{client}, err
}

// Job is a discarded job of one tenant.
type Job struct {
	ID       int64
	Kind     string
	Args     []byte // the JSON of CloseDay or CompleteClosure
	Attempts int
	FailedAt time.Time
	Error    string // of the last attempt
}

// Failed lists the oldest 100 discarded jobs of the tenant.
func (q *Queue) Failed(ctx context.Context, tx pgx.Tx, tenantID id.ID) ([]Job, error) {
	list, err := q.client.JobListTx(ctx, tx, river.NewJobListParams().
		States(rivertype.JobStateDiscarded).
		Where("args->>'tenant_id' = @tenant_id", river.NamedArgs{"tenant_id": tenantID.String()}).
		OrderBy(river.JobListOrderByID, river.SortOrderAsc).First(100))
	if err != nil {
		return nil, err
	}
	var jobs []Job
	for _, row := range list.Jobs {
		job := Job{ID: row.ID, Kind: row.Kind, Args: row.EncodedArgs, Attempts: row.Attempt}
		if row.FinalizedAt != nil {
			job.FailedAt = *row.FinalizedAt
		}
		if n := len(row.Errors); n > 0 {
			job.Error = row.Errors[n-1].Error
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}

// Retry makes a discarded job of the tenant available again, in the
// caller's transaction. It reports false if there is no such job.
func (q *Queue) Retry(ctx context.Context, tx pgx.Tx, tenantID id.ID, jobID int64) (bool, error) {
	row, err := q.client.JobGetTx(ctx, tx, jobID)
	if errors.Is(err, river.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var args struct {
		TenantID string `json:"tenant_id"`
	}
	if err := json.Unmarshal(row.EncodedArgs, &args); err != nil {
		return false, err
	}
	if row.State != rivertype.JobStateDiscarded || args.TenantID != tenantID.String() {
		return false, nil
	}
	_, err = q.client.JobRetryTx(ctx, tx, jobID)
	return true, err
}
