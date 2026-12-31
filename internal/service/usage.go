package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/domain"
	"github.com/google/uuid"
)

const (
	usageWriteTimeout = 5 * time.Second
	// usageNotQueued is the failure code of a job that never reached a worker.
	usageNotQueued = "not_queued"
)

// Opened says where a session was opened from, for the usage log.
type Opened struct {
	Tool      string
	VisitorID uuid.UUID
}

type usageStore interface {
	Create(ctx context.Context, u domain.UsageSession) error
	AddEvent(ctx context.Context, id uuid.UUID, e domain.UsageEvent) error
}

// Usage keeps the usage log: which tools a session used and how each job
// ended. A failure to write it is logged and otherwise ignored, so it can
// never cost a user their job.
type Usage struct {
	store usageStore
	log   *slog.Logger
	ttl   time.Duration
}

func NewUsage(store usageStore, log *slog.Logger, ttl time.Duration) *Usage {
	return &Usage{store: store, log: log, ttl: ttl}
}

// Start opens the record of the session that source, its first job, belongs
// to. It has to come before the job is queued, or a quick worker could finish
// with no record to add to.
func (u *Usage) Start(ctx context.Context, source domain.Job, visitorID uuid.UUID) {
	ctx, cancel := usageContext(ctx)
	defer cancel()
	err := u.store.Create(ctx, domain.UsageSession{
		ID:        source.UsageID,
		VisitorID: visitorID,
		Kind:      source.Kind,
		StartedAt: source.CreatedAt,
		ExpiresAt: source.CreatedAt.Add(u.ttl),
	})
	if err != nil {
		u.log.Warn("failed to start a usage record", "error", err)
	}
}

// Finish adds a finished job to its session's record.
func (u *Usage) Finish(ctx context.Context, job domain.Job) {
	if job.UsageID == uuid.Nil {
		return // from before there was a usage log
	}
	at := time.Now().UTC()
	if job.FinishedAt != nil {
		at = *job.FinishedAt
	}
	ctx, cancel := usageContext(ctx)
	defer cancel()
	err := u.store.AddEvent(ctx, job.UsageID, domain.UsageEvent{
		JobUsage: job.Usage, Status: job.Status, Code: job.ErrorCode, At: at,
	})
	if err != nil {
		u.log.Warn("failed to add to a usage record", "error", err)
	}
}

// usageContext outlives the request: a client that hangs up is still counted.
func usageContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), usageWriteTimeout)
}
