package service

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/domain"
	"github.com/google/uuid"
)

// CreateAudio opens an uploaded audio file. Version 0 is queued at once and
// the session stays locked until the worker has measured the original.
func (s *SessionService) CreateAudio(ctx context.Context, fileID uuid.UUID, opened Opened) (SessionView, error) {
	file, err := s.files.Get(ctx, fileID)
	if err != nil {
		return SessionView{}, err
	}
	// A file the client has not reported uploading may have no object behind
	// it at all, so it must not reach a worker.
	if !file.IsUsable() {
		return SessionView{}, fmt.Errorf("%w: file %s is %s, not ready", domain.ErrInvalidInput, file.ID, file.Status)
	}
	if file.Kind != contracts.KindAudio {
		return SessionView{}, fmt.Errorf("%w: file %s is not an audio file", domain.ErrInvalidInput, file.ID)
	}

	now := time.Now().UTC()
	session := domain.Session{
		ID:            uuid.New(),
		Kind:          contracts.KindAudio,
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
		Kind:      contracts.KindAudio,
		Operation: contracts.OpSource,
		Status:    contracts.StatusQueued,
		UsageID:   uuid.New(),
		Usage:     usageOf(contracts.KindAudio, opened.Tool, string(contracts.OpSource)),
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
	return s.Get(ctx, contracts.KindAudio, session.ID)
}

// EditAudio makes a new version from the head. The worker makes it from the
// original with every step from there to here, so the message carries the
// whole chain. It fails with ErrBusy while another operation runs.
func (s *SessionService) EditAudio(ctx context.Context, id uuid.UUID, in AudioEditInput) (SessionView, error) {
	session, err := s.load(ctx, contracts.KindAudio, id)
	if err != nil {
		return SessionView{}, err
	}
	if session.Locked(time.Now()) {
		return SessionView{}, domain.ErrBusy
	}
	jobs, err := s.jobs.ListBySession(ctx, id)
	if err != nil {
		return SessionView{}, err
	}
	chain := chainTo(jobs, session.HeadID)
	if len(chain) == 0 {
		return SessionView{}, domain.ErrNotFound
	}
	head := chain[len(chain)-1]
	if head.Status != contracts.StatusSucceeded || head.AudioEncode == nil || head.Audio == nil {
		return SessionView{}, fmt.Errorf("%w: the audio could not be opened", domain.ErrInvalidInput)
	}

	var step *contracts.AudioStep
	if in.Step != nil {
		clean, err := normalizeAudioStep(*in.Step, head.Audio.DurationMs)
		if err != nil {
			return SessionView{}, fmt.Errorf("%w: %s: %v", domain.ErrInvalidInput, in.Step.Op, err)
		}
		step = &clean
	}
	enc, err := mergeAudioEncode(*head.AudioEncode, in.Encode)
	if err != nil {
		return SessionView{}, err
	}
	if step == nil && enc == *head.AudioEncode && inFormat(head, enc.Format) {
		return SessionView{}, fmt.Errorf("%w: nothing to change", domain.ErrInvalidInput)
	}

	var added []uuid.UUID
	steps := make([]contracts.AudioStep, 0, len(chain))
	for _, j := range chain {
		if j.AudioStep != nil {
			steps = append(steps, *j.AudioStep)
		}
	}
	if step != nil {
		steps = append(steps, *step)
		if step.Op == contracts.AudioJoin {
			for _, raw := range step.Files {
				if id, err := uuid.Parse(raw); err == nil { // joinInputs reports a bad one
					added = append(added, id)
				}
			}
		}
	}
	// Every version is made from the original, so the files every join of
	// the chain added are read again, in chain order.
	inputs, err := s.joinInputs(ctx, steps)
	if err != nil {
		return SessionView{}, err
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
	if err := s.extend(ctx, locked, jobID, added); err != nil {
		return SessionView{}, err
	}

	stepOp := ""
	if step != nil {
		stepOp = string(step.Op)
	}
	converted := enc.Format != head.AudioEncode.Format || !inFormat(head, enc.Format)

	now := time.Now().UTC()
	job := domain.Job{
		ID:          jobID,
		FileID:      file.ID,
		SessionID:   id,
		ParentID:    head.ID,
		Seq:         locked.NextSeq - 1,
		Kind:        contracts.KindAudio,
		Operation:   contracts.OpEdit,
		Status:      contracts.StatusQueued,
		AudioStep:   step,
		AudioEncode: &enc,
		UsageID:     head.UsageID,
		Usage:       usageOf(contracts.KindAudio, in.Tool, encodedOperations(stepOp, converted)...),
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := s.jobs.Create(ctx, job); err != nil {
		s.release(ctx, id, jobID, "")
		return SessionView{}, err
	}

	msg := s.message(file, locked, job)
	// Always the original: the steps are applied to it in one go.
	msg.InputKey = file.StorageKey
	msg.AudioSteps = steps
	msg.AudioEncode = &enc
	msg.Inputs = inputs
	if err := s.publish(ctx, locked, job, msg); err != nil {
		return SessionView{}, err
	}
	return s.Get(ctx, contracts.KindAudio, id)
}

// joinInputs loads the files the join steps of a chain add, in order, and
// checks that each one is an uploaded audio file.
func (s *SessionService) joinInputs(ctx context.Context, steps []contracts.AudioStep) ([]contracts.Input, error) {
	var files []domain.File
	for _, step := range steps {
		if step.Op != contracts.AudioJoin {
			continue
		}
		for _, raw := range step.Files {
			id, err := uuid.Parse(raw)
			if err != nil {
				return nil, fmt.Errorf("%w: %q is not a file id", domain.ErrInvalidInput, raw)
			}
			file, err := s.files.Get(ctx, id)
			if err != nil {
				return nil, err
			}
			// A file the client has not reported uploading may have no
			// object behind it at all, so it must not reach a worker.
			if !file.IsUsable() {
				return nil, fmt.Errorf("%w: file %s is %s, not ready", domain.ErrInvalidInput, file.ID, file.Status)
			}
			if file.Kind != contracts.KindAudio {
				return nil, fmt.Errorf("%w: file %s is not an audio file", domain.ErrInvalidInput, file.ID)
			}
			files = append(files, file)
		}
	}
	if len(files) == 0 {
		return nil, nil
	}
	return inputsOf(files), nil
}

// chainTo is the versions from the original to the one with id, oldest
// first, or nil when id is not among jobs. The walk is bounded in case of a
// broken chain.
func chainTo(jobs []domain.Job, id uuid.UUID) []domain.Job {
	byID := make(map[uuid.UUID]domain.Job, len(jobs))
	for _, j := range jobs {
		byID[j.ID] = j
	}
	var rev []domain.Job
	for cur, ok := byID[id]; ok && len(rev) <= contracts.MaxVersions; cur, ok = byID[cur.ParentID] {
		rev = append(rev, cur)
		if cur.ParentID == uuid.Nil {
			break
		}
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// inFormat reports whether a version's file is already written in format.
// An edit's always is; the original may only read as one (an AIFF reads as
// WAV, a raw AAC stream as M4A), and then writing it in that format is a
// change.
func inFormat(j domain.Job, format string) bool {
	if j.Operation != contracts.OpSource {
		return true
	}
	ext, _, _ := contracts.AudioFormatInfo(format)
	return strings.EqualFold(path.Ext(j.ResultName), ext)
}
