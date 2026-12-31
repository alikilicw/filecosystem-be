package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/domain"
	"github.com/alikilicw/filecosystem-be/internal/queue"
	"github.com/alikilicw/filecosystem-be/internal/repository"
	"github.com/alikilicw/filecosystem-be/internal/storage"
	"github.com/google/uuid"
)

const (
	// lockTTL is how long one operation may hold a session. It is longer than
	// the worker's own job timeout, so a lock only lapses when a job was lost.
	lockTTL = 12 * time.Minute
)

// failedMessage is what a user sees when a worker fails; the worker's own
// error is logged and kept on the job, not shown. A failure code names a
// cause the user can do something about.
func failedMessage(kind contracts.Kind, code ...string) string {
	if len(code) > 0 {
		switch code[0] {
		case contracts.FailEncrypted:
			return "The PDF is password protected."
		case contracts.FailWrongPassword:
			return "The password does not open the PDF."
		case contracts.FailTooManyPages:
			return fmt.Sprintf("A document can have at most %d pages.", contracts.MaxDocumentPages)
		case contracts.FailUnreadable:
			if kind == contracts.KindAudio {
				return "The file is damaged or is not an audio file."
			}
			return "The file is damaged or is not a PDF, an office document or an image."
		case contracts.FailConvert:
			return "The office document could not be converted to PDF."
		case contracts.FailNothingToRead:
			return "Every page already has text: there is nothing to read."
		case contracts.FailWord:
			return "The PDF could not be turned into a Word file."
		case contracts.FailTooLong:
			return fmt.Sprintf("An audio file can be at most %d minutes long.", contracts.MaxAudioDurationMs/60000)
		}
	}
	switch kind {
	case contracts.KindDocument:
		return "The document could not be processed."
	case contracts.KindAudio:
		return "The audio could not be processed."
	}
	return "The image could not be processed."
}

// SessionService runs editing sessions, for images and documents alike. Every
// operation is done by a worker; the API only validates, records versions and
// moves the head. Each family has its own routes, and a session is only ever
// reachable through the routes of its own family.
type SessionService struct {
	files    *repository.FileRepository
	sessions *repository.SessionRepository
	jobs     *repository.JobRepository
	queue    *queue.Client
	storage  *storage.Storage
	expiry   *Expiry
	usage    *Usage
	log      *slog.Logger
}

func NewSessionService(
	files *repository.FileRepository,
	sessions *repository.SessionRepository,
	jobs *repository.JobRepository,
	q *queue.Client,
	store *storage.Storage,
	expiry *Expiry,
	usage *Usage,
	log *slog.Logger,
) *SessionService {
	return &SessionService{files: files, sessions: sessions, jobs: jobs, queue: q, storage: store, expiry: expiry, usage: usage, log: log}
}

// EditInput is one operation: at most one step, and any change to how the
// result is written. At least one of them must be set.
type EditInput struct {
	// Tool is the tool page the edit was made on, for the usage log.
	Tool   string
	Step   *contracts.ImageStep
	Encode *EncodeChange
}

// Create opens an upload for editing. Version 0 is queued at once and the
// session stays locked until the worker has read the original.
func (s *SessionService) Create(ctx context.Context, fileID uuid.UUID, opened Opened) (SessionView, error) {
	file, err := s.files.Get(ctx, fileID)
	if err != nil {
		return SessionView{}, err
	}
	// A file the client has not reported uploading may have no object behind it
	// at all, so it must not reach a worker.
	if !file.IsUsable() {
		return SessionView{}, fmt.Errorf("%w: file %s is %s, not ready", domain.ErrInvalidInput, file.ID, file.Status)
	}
	if file.Kind != contracts.KindImage {
		return SessionView{}, fmt.Errorf("%w: file %s is not an image", domain.ErrInvalidInput, file.ID)
	}

	now := time.Now().UTC()
	session := domain.Session{
		ID:            uuid.New(),
		Kind:          contracts.KindImage,
		FileID:        file.ID,
		FileIDs:       []uuid.UUID{file.ID},
		NextSeq:       1,
		LockExpiresAt: now.Add(lockTTL),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	job := domain.Job{
		ID:        uuid.New(),
		FileID:    file.ID,
		SessionID: session.ID,
		Seq:       0,
		Kind:      contracts.KindImage,
		Operation: contracts.OpSource,
		Status:    contracts.StatusQueued,
		UsageID:   uuid.New(),
		Usage:     usageOf(contracts.KindImage, opened.Tool, string(contracts.OpSource)),
		CreatedAt: now,
		UpdatedAt: now,
	}
	session.SourceID, session.HeadID, session.LockJobID = job.ID, job.ID, job.ID

	if err := s.expiry.Touch(ctx, session.Uploads()); err != nil {
		return SessionView{}, err
	}
	if err := s.jobs.Create(ctx, job); err != nil {
		return SessionView{}, err
	}
	if err := s.sessions.Create(ctx, session); err != nil {
		return SessionView{}, err
	}

	s.usage.Start(ctx, job, opened.VisitorID)

	msg := s.message(file, session, job)
	msg.InputKey = file.StorageKey
	if err := s.publish(ctx, session, job, msg); err != nil {
		return SessionView{}, err
	}
	return s.Get(ctx, contracts.KindImage, session.ID)
}

// Edit makes a new version from the head. It fails with ErrBusy while
// another operation runs.
func (s *SessionService) Edit(ctx context.Context, id uuid.UUID, in EditInput) (SessionView, error) {
	var step *contracts.ImageStep
	if in.Step != nil {
		clean, err := normalizeStep(*in.Step)
		if err != nil {
			return SessionView{}, fmt.Errorf("%w: %s: %v", domain.ErrInvalidInput, in.Step.Op, err)
		}
		step = &clean
	}

	session, err := s.load(ctx, contracts.KindImage, id)
	if err != nil {
		return SessionView{}, err
	}
	if session.Locked(time.Now()) {
		return SessionView{}, domain.ErrBusy
	}
	head, err := s.jobs.Get(ctx, session.HeadID)
	if err != nil {
		return SessionView{}, err
	}
	if head.Status != contracts.StatusSucceeded || head.Encode == nil {
		return SessionView{}, fmt.Errorf("%w: the image could not be opened", domain.ErrInvalidInput)
	}

	enc, err := mergeEncode(*head.Encode, in.Encode)
	if err != nil {
		return SessionView{}, err
	}
	if step == nil && enc == *head.Encode {
		return SessionView{}, fmt.Errorf("%w: nothing to change", domain.ErrInvalidInput)
	}

	file, err := s.files.Get(ctx, session.FileID)
	if err != nil {
		return SessionView{}, err
	}

	jobID := uuid.New()
	locked, err := s.sessions.Acquire(ctx, id, jobID, lockTTL)
	if err != nil {
		return SessionView{}, err
	}
	if locked.HeadID != head.ID {
		// Undo or another edit moved the head between the read and the lock.
		s.release(ctx, id, jobID, "")
		return SessionView{}, domain.ErrBusy
	}
	if err := s.extend(ctx, locked, jobID, nil); err != nil {
		return SessionView{}, err
	}

	stepOp := ""
	if step != nil {
		stepOp = string(step.Op)
	}

	now := time.Now().UTC()
	job := domain.Job{
		ID:        jobID,
		FileID:    file.ID,
		SessionID: id,
		ParentID:  head.ID,
		Seq:       locked.NextSeq - 1,
		Kind:      contracts.KindImage,
		Operation: contracts.OpEdit,
		Status:    contracts.StatusQueued,
		Step:      step,
		Encode:    &enc,
		Animation: head.Animation,
		UsageID:   head.UsageID,
		Usage:     usageOf(contracts.KindImage, in.Tool, encodedOperations(stepOp, enc.Format != head.Encode.Format)...),
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.jobs.Create(ctx, job); err != nil {
		s.release(ctx, id, jobID, "")
		return SessionView{}, err
	}

	msg := s.message(file, locked, job)
	msg.InputKey = head.IntermediateKey
	msg.Animation = head.Animation
	msg.Step = step
	msg.Encode = &enc
	if err := s.publish(ctx, locked, job, msg); err != nil {
		return SessionView{}, err
	}
	return s.Get(ctx, contracts.KindImage, id)
}

// Undo moves the head back to its parent.
func (s *SessionService) Undo(ctx context.Context, kind contracts.Kind, id uuid.UUID) (SessionView, error) {
	return s.moveHead(ctx, kind, id, func(session domain.Session, head domain.Job) (uuid.UUID, error) {
		if head.ParentID == uuid.Nil {
			return uuid.Nil, fmt.Errorf("%w: nothing to undo", domain.ErrInvalidInput)
		}
		return head.ParentID, nil
	})
}

// Reset moves the head back to the original.
func (s *SessionService) Reset(ctx context.Context, kind contracts.Kind, id uuid.UUID) (SessionView, error) {
	return s.moveHead(ctx, kind, id, func(session domain.Session, head domain.Job) (uuid.UUID, error) {
		if head.ID == session.SourceID {
			return uuid.Nil, fmt.Errorf("%w: nothing to reset", domain.ErrInvalidInput)
		}
		return session.SourceID, nil
	})
}

func (s *SessionService) moveHead(ctx context.Context, kind contracts.Kind, id uuid.UUID, target func(domain.Session, domain.Job) (uuid.UUID, error)) (SessionView, error) {
	session, err := s.load(ctx, kind, id)
	if err != nil {
		return SessionView{}, err
	}
	if session.Locked(time.Now()) {
		return SessionView{}, domain.ErrBusy
	}
	head, err := s.jobs.Get(ctx, session.HeadID)
	if err != nil {
		return SessionView{}, err
	}
	to, err := target(session, head)
	if err != nil {
		return SessionView{}, err
	}
	if err := s.sessions.MoveHead(ctx, id, head.ID, to); err != nil {
		return SessionView{}, err
	}
	if err := s.expiry.Touch(ctx, session.Uploads()); err != nil {
		return SessionView{}, err
	}
	return s.Get(ctx, kind, id)
}

// DownloadURL links to the head version's file: the upload itself while
// nothing has been changed, otherwise the head's result.
func (s *SessionService) DownloadURL(ctx context.Context, kind contracts.Kind, id uuid.UUID) (string, error) {
	session, err := s.load(ctx, kind, id)
	if err != nil {
		return "", err
	}
	head, err := s.jobs.Get(ctx, session.HeadID)
	if err != nil {
		return "", err
	}
	if head.Status != contracts.StatusSucceeded || head.ResultKey == "" {
		return "", fmt.Errorf("%w: the %s is not ready yet", domain.ErrInvalidInput, kind)
	}
	return s.storage.DownloadURL(ctx, head.ResultKey, head.ResultName)
}

// ApplyResult records a worker's outcome and releases the session: a new
// version becomes the head, a failure leaves the head where it was.
func (s *SessionService) ApplyResult(ctx context.Context, res contracts.JobResult) error {
	job, ok, err := s.jobs.ApplyResult(ctx, res)
	if err != nil {
		return err
	}
	if !ok {
		return s.discardIfDeleted(ctx, res)
	}
	s.usage.Finish(ctx, job)

	succeeded := res.Status == contracts.StatusSucceeded
	reason := ""
	if !succeeded {
		reason = failedMessage(job.Kind, res.Code)
		s.log.Warn("job failed", "kind", job.Kind, "job_id", job.ID, "session_id", job.SessionID, "error", res.Error)
	}
	finished, err := s.sessions.Finish(ctx, job.SessionID, job.ID, succeeded, reason)
	if err != nil || finished {
		return err
	}
	// Usually the lock lapsed. If the session was deleted while this job was
	// being queued, though, nothing else will ever clean up after it.
	if _, err := s.sessions.Get(ctx, job.SessionID); !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if err := s.expiry.deleteSessionObjects(ctx, job.SessionID.String()); err != nil {
		return err
	}
	return s.jobs.DeleteBySession(ctx, job.SessionID)
}

// discardIfDeleted handles a result no running job is waiting for. That is
// either a message delivered twice, which changes nothing, or a worker that
// finished after its file was deleted, whose objects have to go too.
func (s *SessionService) discardIfDeleted(ctx context.Context, res contracts.JobResult) error {
	id, err := uuid.Parse(res.JobID)
	if err != nil {
		return fmt.Errorf("parse job id %q: %w", res.JobID, err)
	}
	if _, err := s.jobs.Get(ctx, id); !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	for _, key := range []string{res.ResultKey, res.IntermediateKey, res.PreviewKey} {
		if session := sessionOfKey(key); session != "" {
			return s.expiry.deleteSessionObjects(ctx, session)
		}
	}
	return nil
}

// Delete removes a session at once: every upload it used and everything made
// from them. It works while an operation runs; what that still produces is
// discarded when the worker reports it.
func (s *SessionService) Delete(ctx context.Context, kind contracts.Kind, id uuid.UUID) error {
	session, err := s.load(ctx, kind, id)
	if err != nil {
		return err
	}
	var files []repository.ExpiredFile
	for _, fileID := range session.Uploads() {
		file, err := s.files.Get(ctx, fileID)
		if errors.Is(err, domain.ErrNotFound) {
			continue // expired already, and the sweep has it
		}
		if err != nil {
			return err
		}
		files = append(files, repository.ExpiredFile{ID: file.ID.String(), StorageKey: file.StorageKey})
	}
	return s.expiry.DeleteNow(ctx, files)
}

// extend restarts the idle period for an edit that holds the session's lock,
// and ties the uploads the edit adds to the session. When the session has
// expired the lock is released and ErrNotFound returned.
func (s *SessionService) extend(ctx context.Context, session domain.Session, jobID uuid.UUID, added []uuid.UUID) error {
	err := s.sessions.AddFiles(ctx, session.ID, added)
	if err == nil {
		session.FileIDs = append(session.FileIDs, added...)
		err = s.expiry.Touch(ctx, session.Uploads())
	}
	if err != nil {
		s.release(ctx, session.ID, jobID, "")
	}
	return err
}

func (s *SessionService) message(file domain.File, session domain.Session, job domain.Job) contracts.JobMessage {
	return contracts.JobMessage{
		JobID:        job.ID.String(),
		FileID:       file.ID.String(),
		SessionID:    session.ID.String(),
		Seq:          job.Seq,
		Kind:         job.Kind,
		Operation:    job.Operation,
		SourceKey:    file.StorageKey,
		SourceName:   file.OriginalName,
		SourceMime:   file.MimeType,
		OutputPrefix: fmt.Sprintf(sessionsPrefix+"%s/%s/", session.ID, job.ID),
		CreatedAt:    job.CreatedAt,
	}
}

// publish queues a job. When that fails the job is marked failed and the
// session released, so the user can simply try again.
func (s *SessionService) publish(ctx context.Context, session domain.Session, job domain.Job, msg contracts.JobMessage) error {
	body, err := json.Marshal(msg)
	if err == nil {
		err = s.queue.Publish(ctx, contracts.ExchangeJobs, contracts.RoutingKey(msg.Kind), body)
	}
	if err == nil {
		return nil
	}
	if markErr := s.jobs.MarkFailed(ctx, job.ID, "job could not be queued"); markErr != nil {
		s.log.Error("failed to mark unqueued job", "job_id", job.ID, "error", markErr)
	}
	job.Status, job.ErrorCode = contracts.StatusFailed, usageNotQueued
	s.usage.Finish(ctx, job)
	s.release(ctx, session.ID, job.ID, failedMessage(job.Kind))
	return fmt.Errorf("publish job: %w", err)
}

// load reads a session of the given family. A session of another family is
// reported as not found, so an image route can never act on a document, and
// so is one whose file has expired but is not deleted yet.
func (s *SessionService) load(ctx context.Context, kind contracts.Kind, id uuid.UUID) (domain.Session, error) {
	session, err := s.sessions.Get(ctx, id)
	if err != nil {
		return domain.Session{}, err
	}
	if session.Kind != kind {
		return domain.Session{}, domain.ErrNotFound
	}
	if _, err := s.files.Get(ctx, session.FileID); err != nil {
		return domain.Session{}, err
	}
	return session, nil
}

func (s *SessionService) release(ctx context.Context, id, jobID uuid.UUID, reason string) {
	if _, err := s.sessions.Finish(ctx, id, jobID, false, reason); err != nil {
		s.log.Error("failed to release session", "session_id", id, "job_id", jobID, "error", err)
	}
}
