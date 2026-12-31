package service

import (
	"context"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/domain"
	"github.com/google/uuid"
)

// VersionView is one version as the editor sees it. Width and Height are one
// frame's size; SizeBytes is the exact size of the file a download gives.
type VersionView struct {
	ID      uuid.UUID               `json:"id"`
	Step    *contracts.ImageStep    `json:"step,omitempty"`
	DocStep *contracts.DocumentStep `json:"doc_step,omitempty"`
	// AudioStep, AudioEncode and Audio describe an audio version. Audio's
	// waveform is filled for the head only.
	AudioStep   *contracts.AudioStep   `json:"audio_step,omitempty"`
	AudioEncode *contracts.AudioEncode `json:"audio_encode,omitempty"`
	Audio       *contracts.AudioInfo   `json:"audio,omitempty"`
	Encode      *EncodeView            `json:"encode,omitempty"`
	Animation   *AnimationView         `json:"animation,omitempty"`
	Width       int                    `json:"width,omitempty"`
	Height      int                    `json:"height,omitempty"`
	FileName    string                 `json:"file_name,omitempty"`
	SizeBytes   int64                  `json:"size_bytes,omitempty"`
	MimeType    string                 `json:"mime_type,omitempty"`
	PreviewURL  string                 `json:"preview_url,omitempty"`
	// PageCount is a document version's number of pages.
	PageCount int `json:"page_count,omitempty"`
	// Pages is filled for the head of a document session only: it is one URL
	// per page, too many to repeat for every version in the history.
	Pages []PageView `json:"pages,omitempty"`
}

// EncodeView is the part of contracts.Encode the editor shows or starts its
// settings from.
type EncodeView struct {
	Format       string `json:"format"`
	Quality      int    `json:"quality,omitempty"`
	Lossless     bool   `json:"lossless,omitempty"`
	Palette      bool   `json:"palette,omitempty"`
	Compression  string `json:"compression,omitempty"`
	KeepMetadata bool   `json:"keep_metadata"`
	TargetBytes  int64  `json:"target_bytes,omitempty"`
}

// AnimationView says how many frames an image has.
type AnimationView struct {
	Frames int `json:"frames"`
}

// PageView is one page of a document. ID names its preview, which several
// versions share, so the editor can keep an image it already loaded even
// though the URL is signed afresh on every read. The preview is upright;
// Rotate is how far to turn it clockwise.
type PageView struct {
	ID         string  `json:"id"`
	PreviewURL string  `json:"preview_url"`
	Width      float64 `json:"width"`
	Height     float64 `json:"height"`
	Rotate     int     `json:"rotate"`
	// File is the id of the SourceView the page came from, when known.
	File string `json:"file,omitempty"`
}

// SessionView is everything the editor needs to draw a session. Head is nil
// until the original has been opened.
type SessionView struct {
	ID         uuid.UUID `json:"id"`
	Processing bool      `json:"processing"`
	Error      string    `json:"error,omitempty"`
	// ErrorCode is the contracts.Fail* code behind Error, when there is one,
	// so the client can say it in the user's language.
	ErrorCode string       `json:"error_code,omitempty"`
	Head      *VersionView `json:"head,omitempty"`
	// History is the chain from the original to the head.
	History  []VersionView `json:"history"`
	CanUndo  bool          `json:"can_undo"`
	Edited   bool          `json:"edited"`
	Original OriginalView  `json:"original"`
	// Sources are the uploads a document's pages came from, in the order they
	// were added. One whose pages have all been removed since stays listed.
	Sources []SourceView `json:"sources,omitempty"`
	// ExpiresIn is how many seconds are left until the session is deleted,
	// if nothing is edited. A duration rather than a time, so a client whose
	// clock is wrong still gets it right.
	ExpiresIn int64 `json:"expires_in"`
}

// SourceView is one upload that pages of a document came from.
type SourceView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type OriginalView struct {
	Name      string `json:"name"`
	SizeBytes int64  `json:"size_bytes"`
	MimeType  string `json:"mime_type"`
}

func (s *SessionService) Get(ctx context.Context, kind contracts.Kind, id uuid.UUID) (SessionView, error) {
	session, err := s.load(ctx, kind, id)
	if err != nil {
		return SessionView{}, err
	}
	jobs, err := s.jobs.ListBySession(ctx, id)
	if err != nil {
		return SessionView{}, err
	}
	file, err := s.files.Get(ctx, session.FileID)
	if err != nil {
		return SessionView{}, err
	}

	byID := make(map[uuid.UUID]domain.Job, len(jobs))
	for _, j := range jobs {
		byID[j.ID] = j
	}

	v := SessionView{
		ID:      session.ID,
		Error:   session.LastError,
		History: []VersionView{},
		Original: OriginalView{
			Name:      file.OriginalName,
			SizeBytes: file.SizeBytes,
			MimeType:  file.MimeType,
		},
		ExpiresIn: max(0, int64(time.Until(file.ExpiresAt).Seconds())),
	}

	now := time.Now()
	if session.LockJobID != uuid.Nil {
		if pending, ok := byID[session.LockJobID]; ok {
			switch {
			case session.Locked(now):
				v.Processing = true
			case !pending.IsTerminal():
				v.Error = "The operation took too long and was abandoned."
			}
		}
	}

	if v.Error != "" && !v.Processing {
		v.ErrorCode = lastFailureCode(jobs)
	}

	head, ok := byID[session.HeadID]
	if !ok || head.Status != contracts.StatusSucceeded {
		if ok && head.Status == contracts.StatusFailed && v.Error == "" {
			v.Error = failedMessage(session.Kind, head.ErrorCode)
			v.ErrorCode = head.ErrorCode
		}
		return v, nil
	}

	// Walk from the head back to the original; parents always exist, but the
	// walk is bounded in case of a broken chain.
	chain := []domain.Job{}
	for cur, ok := head, true; ok && len(chain) <= contracts.MaxVersions; cur, ok = byID[cur.ParentID] {
		chain = append(chain, cur)
		if cur.ParentID == uuid.Nil {
			break
		}
	}
	for i := len(chain) - 1; i >= 0; i-- {
		v.History = append(v.History, s.version(ctx, chain[i]))
	}
	hv := v.History[len(v.History)-1]
	hv.Pages = s.pages(ctx, head)
	hv.Audio = head.Audio
	v.Head = &hv
	if v.Sources, err = s.sources(ctx, session, chain); err != nil {
		return SessionView{}, err
	}
	v.CanUndo = head.ParentID != uuid.Nil
	v.Edited = head.ID != session.SourceID
	return v, nil
}

func (s *SessionService) version(ctx context.Context, j domain.Job) VersionView {
	v := VersionView{
		ID:          j.ID,
		Step:        j.Step,
		DocStep:     j.DocStep,
		AudioStep:   j.AudioStep,
		AudioEncode: j.AudioEncode,
		Audio:       withoutPeaks(j.Audio),
		PageCount:   len(j.Pages),
		Encode:      encodeView(j.Encode),
		Animation:   animationView(j.Animation),
		Width:       j.Width,
		Height:      j.Height,
		FileName:    j.ResultName,
		SizeBytes:   j.ResultSize,
		MimeType:    j.ResultMime,
	}
	if j.PreviewKey != "" {
		if url, err := s.storage.ObjectURL(ctx, j.PreviewKey); err != nil {
			s.log.Error("failed to build preview url", "job_id", j.ID, "error", err)
		} else {
			v.PreviewURL = url
		}
	}
	return v
}

func (s *SessionService) pages(ctx context.Context, j domain.Job) []PageView {
	if len(j.Pages) == 0 {
		return nil
	}
	out := make([]PageView, 0, len(j.Pages))
	for _, p := range j.Pages {
		url, err := s.storage.ObjectURL(ctx, p.PreviewKey)
		if err != nil {
			s.log.Error("failed to build page preview url", "job_id", j.ID, "error", err)
			url = ""
		}
		out = append(out, PageView{
			ID:         p.PreviewKey,
			PreviewURL: url,
			Width:      p.Width,
			Height:     p.Height,
			Rotate:     p.Rotate,
			File:       p.File,
		})
	}
	return out
}

// sources names the uploads the pages of chain came from.
func (s *SessionService) sources(ctx context.Context, session domain.Session, chain []domain.Job) ([]SourceView, error) {
	ids := sourceIDs(session, chain)
	if len(ids) == 0 {
		return nil, nil
	}
	names, err := s.files.Names(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]SourceView, 0, len(ids))
	for _, id := range ids {
		out = append(out, SourceView{ID: id.String(), Name: names[id]})
	}
	return out, nil
}

// sourceIDs lists the uploads that any version in chain has a page of, in the
// order the session got them. The whole chain counts, not only its head, so a
// file keeps its place in the list when its pages are removed.
func sourceIDs(session domain.Session, chain []domain.Job) []uuid.UUID {
	used := map[string]bool{}
	for _, j := range chain {
		for _, p := range j.Pages {
			used[p.File] = true
		}
	}
	var ids []uuid.UUID
	for _, id := range session.Uploads() {
		if used[id.String()] {
			ids = append(ids, id)
		}
	}
	return ids
}

// lastFailureCode is the failure code of the most recent failed version.
func lastFailureCode(jobs []domain.Job) string {
	for i := len(jobs) - 1; i >= 0; i-- {
		if jobs[i].Status == contracts.StatusFailed {
			return jobs[i].ErrorCode
		}
	}
	return ""
}

func encodeView(e *contracts.Encode) *EncodeView {
	if e == nil {
		return nil
	}
	return &EncodeView{
		Format:       e.Format,
		Quality:      e.Quality,
		Lossless:     e.Lossless,
		Palette:      e.Palette,
		Compression:  e.Compression,
		KeepMetadata: e.KeepMetadata,
		TargetBytes:  e.TargetBytes,
	}
}

func animationView(a *contracts.Animation) *AnimationView {
	if a == nil {
		return nil
	}
	return &AnimationView{Frames: a.Frames}
}

// withoutPeaks is an audio version's measurements without its waveform,
// which only the head carries.
func withoutPeaks(a *contracts.AudioInfo) *contracts.AudioInfo {
	if a == nil {
		return nil
	}
	out := *a
	out.Peaks = nil
	return &out
}
