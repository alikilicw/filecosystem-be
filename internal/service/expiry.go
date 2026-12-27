package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/domain"
	"github.com/alikilicw/filecosystem-be/internal/repository"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const (
	purgeBatchSize = 200
	purgeWorkers   = 8
	sessionsPrefix = "sessions/"
)

type expiryFiles interface {
	Touch(ctx context.Context, first uuid.UUID, others []uuid.UUID, idle, maxAge time.Duration) (bool, error)
	Expire(ctx context.Context, ids []uuid.UUID) error
	ExpireAbandoned(ctx context.Context, cutoff time.Time) (int64, error)
	ListExpired(ctx context.Context, after string, limit int) ([]repository.ExpiredFile, error)
	Unlink(ctx context.Context, fileID string) ([]string, error)
	Delete(ctx context.Context, fileID string) error
}

type expiryObjects interface {
	Delete(ctx context.Context, key string) error
	DeletePrefix(ctx context.Context, prefix string) error
}

// Expiry decides how long files live and deletes them. A file lasts idle
// after the last edit of the session it is in, and never longer than maxAge
// after its upload was requested.
//
// The database record of a file is the last thing to go. Anything that fails
// on the way leaves the record behind, already expired and so out of reach of
// every request, and the next sweep tries again.
type Expiry struct {
	files     expiryFiles
	objects   expiryObjects
	log       *slog.Logger
	idle      time.Duration
	maxAge    time.Duration
	uploadTTL time.Duration
}

func NewExpiry(files expiryFiles, objects expiryObjects, log *slog.Logger, idle, maxAge, uploadTTL time.Duration) *Expiry {
	return &Expiry{files: files, objects: objects, log: log, idle: idle, maxAge: maxAge, uploadTTL: uploadTTL}
}

// Touch restarts the idle period of the files a session uses. ErrNotFound
// means the first of them, which the session lives as long as, has expired.
func (e *Expiry) Touch(ctx context.Context, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	ok, err := e.files.Touch(ctx, ids[0], ids[1:], e.idle, e.maxAge)
	if err != nil {
		return err
	}
	if !ok {
		return domain.ErrNotFound
	}
	return nil
}

// DeleteNow ends the files and deletes everything made from them. Once they
// are marked expired nobody can reach them through the API, so a failure
// after that is logged and left to the sweep.
func (e *Expiry) DeleteNow(ctx context.Context, files []repository.ExpiredFile) error {
	ids := make([]uuid.UUID, 0, len(files))
	for _, f := range files {
		id, err := uuid.Parse(f.ID)
		if err != nil {
			return fmt.Errorf("parse file id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := e.files.Expire(ctx, ids); err != nil {
		return err
	}
	for _, f := range files {
		if err := e.purge(ctx, f); err != nil {
			e.log.Warn("failed to delete a file, will retry", "file_id", f.ID, "error", err)
		}
	}
	return nil
}

// Sweep deletes every expired file, and expires uploads that never finished.
// It returns how many files it deleted; one that fails is logged and left for
// the next sweep without holding up the rest.
func (e *Expiry) Sweep(ctx context.Context) (int, error) {
	// S3 checks a ticket when an upload starts, so one that began just in time
	// can still be running after its ticket ran out. It gets as long again.
	if _, err := e.files.ExpireAbandoned(ctx, time.Now().UTC().Add(-2*e.uploadTTL)); err != nil {
		return 0, err
	}

	deleted, after := 0, ""
	for {
		batch, err := e.files.ListExpired(ctx, after, purgeBatchSize)
		if err != nil || len(batch) == 0 {
			return deleted, err
		}
		after = batch[len(batch)-1].ID
		deleted += e.purgeAll(ctx, batch)
		if ctx.Err() != nil {
			return deleted, ctx.Err()
		}
	}
}

func (e *Expiry) purgeAll(ctx context.Context, batch []repository.ExpiredFile) int {
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		deleted int
		sem     = make(chan struct{}, purgeWorkers)
	)
	for _, f := range batch {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := e.purge(ctx, f); err != nil {
				e.log.Warn("failed to delete a file, will retry", "file_id", f.ID, "error", err)
				return
			}
			mu.Lock()
			deleted++
			mu.Unlock()
		}()
	}
	wg.Wait()
	return deleted
}

// purge deletes one expired file: its sessions and jobs, then the objects,
// then the file. A session's objects are found by listing its prefix rather
// than from the database, which does not know what a failed job left behind.
func (e *Expiry) purge(ctx context.Context, f repository.ExpiredFile) error {
	sessions, err := e.files.Unlink(ctx, f.ID)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil // deleted by someone else in the meantime
	}
	if err != nil {
		return err
	}
	for _, id := range sessions {
		if err := e.deleteSessionObjects(ctx, id); err != nil {
			return err
		}
	}
	if err := e.objects.Delete(ctx, f.StorageKey); err != nil {
		return err
	}
	return e.files.Delete(ctx, f.ID)
}

func (e *Expiry) deleteSessionObjects(ctx context.Context, sessionID string) error {
	// An empty or odd id must never widen the prefix to other sessions.
	if _, err := uuid.Parse(sessionID); err != nil {
		return fmt.Errorf("parse session id %q: %w", sessionID, err)
	}
	return e.objects.DeletePrefix(ctx, sessionsPrefix+sessionID+"/")
}

// sessionOfKey is the session an object key belongs to, or "".
func sessionOfKey(key string) string {
	rest, ok := strings.CutPrefix(key, sessionsPrefix)
	if !ok {
		return ""
	}
	id, _, ok := strings.Cut(rest, "/")
	if !ok {
		return ""
	}
	return id
}
