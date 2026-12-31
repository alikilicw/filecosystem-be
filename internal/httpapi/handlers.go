package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/service"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()

	checks := map[string]bool{
		"database": s.mongo.Ping(ctx) == nil,
		"queue":    s.queue.Healthy(),
	}

	status := http.StatusOK
	for _, ok := range checks {
		if !ok {
			status = http.StatusServiceUnavailable
		}
	}
	writeJSON(w, status, map[string]any{"ready": status == http.StatusOK, "checks": checks})
}

type createUploadRequest struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
}

// fileView is an upload as the client sees it: the id is all it needs to open
// a session with it or delete it.
type fileView struct {
	ID uuid.UUID `json:"id"`
}

// handleCreateUpload issues the presigned form the browser POSTs the bytes to:
// upload_fields go into a multipart form, followed by the file as the last
// field, named "file". No file bytes ever reach this process.
func (s *Server) handleCreateUpload(w http.ResponseWriter, r *http.Request) {
	var req createUploadRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}

	file, upload, err := s.files.CreateUpload(r.Context(), service.CreateUploadInput{
		Filename:    req.Filename,
		ContentType: req.ContentType,
		SizeBytes:   req.SizeBytes,
	})
	if err != nil {
		writeServiceError(w, s.log, err)
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"file":          fileView{ID: file.ID},
		"upload_url":    upload.URL,
		"upload_fields": upload.Fields,
	})
}

// handleCompleteUpload is the client saying its S3 upload finished, which is
// what makes the file usable as a job source. Calling it twice is safe.
func (s *Server) handleCompleteUpload(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUID(w, chi.URLParam(r, "fileID"), "file_id")
	if !ok {
		return
	}

	file, err := s.files.CompleteUpload(r.Context(), id)
	if err != nil {
		writeServiceError(w, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"file": fileView{ID: file.ID}})
}

// handleDeleteFile removes an upload that no session uses yet.
func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	id, ok := parseUUID(w, chi.URLParam(r, "fileID"), "file_id")
	if !ok {
		return
	}
	if err := s.files.Delete(r.Context(), id); err != nil {
		writeServiceError(w, s.log, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleDelete removes a session of the given family with all its files.
func (s *Server) handleDelete(kind contracts.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := parseUUID(w, chi.URLParam(r, "sessionID"), "session_id")
		if !ok {
			return
		}
		if err := s.sessions.Delete(r.Context(), kind, id); err != nil {
			writeServiceError(w, s.log, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

type createSessionRequest struct {
	FileID string `json:"file_id"`
	// Tool is the tool page the file was opened on, for the usage log.
	Tool string `json:"tool"`
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req createSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	fileID, ok := parseUUID(w, req.FileID, "file_id")
	if !ok {
		return
	}
	session, err := s.sessions.Create(r.Context(), fileID, opened(r, req.Tool))
	if err != nil {
		writeServiceError(w, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"session": session})
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	s.sessionAction(w, r, http.StatusOK, s.kindAction(contracts.KindImage, s.sessions.Get))
}

type editSessionRequest struct {
	Tool   string                `json:"tool"`
	Step   *contracts.ImageStep  `json:"step"`
	Encode *service.EncodeChange `json:"encode"`
}

func (s *Server) handleEditSession(w http.ResponseWriter, r *http.Request) {
	var req editSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if req.Step == nil && req.Encode == nil {
		writeError(w, http.StatusBadRequest, "invalid_input", "step or encode is required")
		return
	}
	s.sessionAction(w, r, http.StatusAccepted, func(ctx context.Context, id uuid.UUID) (service.SessionView, error) {
		return s.sessions.Edit(ctx, id, service.EditInput{Tool: req.Tool, Step: req.Step, Encode: req.Encode})
	})
}

func (s *Server) handleUndoSession(w http.ResponseWriter, r *http.Request) {
	s.sessionAction(w, r, http.StatusOK, s.kindAction(contracts.KindImage, s.sessions.Undo))
}

func (s *Server) handleResetSession(w http.ResponseWriter, r *http.Request) {
	s.sessionAction(w, r, http.StatusOK, s.kindAction(contracts.KindImage, s.sessions.Reset))
}

func (s *Server) handleDownloadSession(w http.ResponseWriter, r *http.Request) {
	s.download(w, r, contracts.KindImage)
}

type createDocumentSessionRequest struct {
	FileIDs []string `json:"file_ids"`
	// Password opens the files that are encrypted PDFs.
	Password string `json:"password"`
	// Repair rewrites every PDF through qpdf as it is opened, which is what
	// the repair tool is; a PDF too damaged to read is repaired either way.
	Repair bool   `json:"repair"`
	Tool   string `json:"tool"`
}

// handleCreateDocumentSession opens the files, in order, as one document.
func (s *Server) handleCreateDocumentSession(w http.ResponseWriter, r *http.Request) {
	var req createDocumentSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	ids := make([]uuid.UUID, 0, len(req.FileIDs))
	for _, raw := range req.FileIDs {
		id, ok := parseUUID(w, raw, "file_id")
		if !ok {
			return
		}
		ids = append(ids, id)
	}
	session, err := s.sessions.CreateDocument(r.Context(), ids, req.Password, req.Repair, opened(r, req.Tool))
	if err != nil {
		writeServiceError(w, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"session": session})
}

func (s *Server) handleGetDocumentSession(w http.ResponseWriter, r *http.Request) {
	s.sessionAction(w, r, http.StatusOK, s.kindAction(contracts.KindDocument, s.sessions.Get))
}

type editDocumentSessionRequest struct {
	Tool string                  `json:"tool"`
	Step *contracts.DocumentStep `json:"step"`
}

func (s *Server) handleEditDocumentSession(w http.ResponseWriter, r *http.Request) {
	var req editDocumentSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if req.Step == nil {
		writeError(w, http.StatusBadRequest, "invalid_input", "step is required")
		return
	}
	s.sessionAction(w, r, http.StatusAccepted, func(ctx context.Context, id uuid.UUID) (service.SessionView, error) {
		return s.sessions.EditDocument(ctx, id, *req.Step, req.Tool)
	})
}

func (s *Server) handleUndoDocumentSession(w http.ResponseWriter, r *http.Request) {
	s.sessionAction(w, r, http.StatusOK, s.kindAction(contracts.KindDocument, s.sessions.Undo))
}

func (s *Server) handleResetDocumentSession(w http.ResponseWriter, r *http.Request) {
	s.sessionAction(w, r, http.StatusOK, s.kindAction(contracts.KindDocument, s.sessions.Reset))
}

func (s *Server) handleDownloadDocumentSession(w http.ResponseWriter, r *http.Request) {
	s.download(w, r, contracts.KindDocument)
}

// handleCreateAudioSession opens one uploaded audio file.
func (s *Server) handleCreateAudioSession(w http.ResponseWriter, r *http.Request) {
	var req createSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	fileID, ok := parseUUID(w, req.FileID, "file_id")
	if !ok {
		return
	}
	session, err := s.sessions.CreateAudio(r.Context(), fileID, opened(r, req.Tool))
	if err != nil {
		writeServiceError(w, s.log, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"session": session})
}

func (s *Server) handleGetAudioSession(w http.ResponseWriter, r *http.Request) {
	s.sessionAction(w, r, http.StatusOK, s.kindAction(contracts.KindAudio, s.sessions.Get))
}

type editAudioSessionRequest struct {
	Tool   string                     `json:"tool"`
	Step   *contracts.AudioStep       `json:"step"`
	Encode *service.AudioEncodeChange `json:"encode"`
}

func (s *Server) handleEditAudioSession(w http.ResponseWriter, r *http.Request) {
	var req editAudioSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if req.Step == nil && req.Encode == nil {
		writeError(w, http.StatusBadRequest, "invalid_input", "step or encode is required")
		return
	}
	s.sessionAction(w, r, http.StatusAccepted, func(ctx context.Context, id uuid.UUID) (service.SessionView, error) {
		return s.sessions.EditAudio(ctx, id, service.AudioEditInput{Tool: req.Tool, Step: req.Step, Encode: req.Encode})
	})
}

func (s *Server) handleUndoAudioSession(w http.ResponseWriter, r *http.Request) {
	s.sessionAction(w, r, http.StatusOK, s.kindAction(contracts.KindAudio, s.sessions.Undo))
}

func (s *Server) handleResetAudioSession(w http.ResponseWriter, r *http.Request) {
	s.sessionAction(w, r, http.StatusOK, s.kindAction(contracts.KindAudio, s.sessions.Reset))
}

func (s *Server) handleDownloadAudioSession(w http.ResponseWriter, r *http.Request) {
	s.download(w, r, contracts.KindAudio)
}

func (s *Server) download(w http.ResponseWriter, r *http.Request, kind contracts.Kind) {
	id, ok := parseUUID(w, chi.URLParam(r, "sessionID"), "session_id")
	if !ok {
		return
	}
	url, err := s.sessions.DownloadURL(r.Context(), kind, id)
	if err != nil {
		writeServiceError(w, s.log, err)
		return
	}
	http.Redirect(w, r, url, http.StatusFound)
}

type sessionFunc func(context.Context, uuid.UUID) (service.SessionView, error)

// kindAction binds a session operation to the family whose routes call it.
func (s *Server) kindAction(kind contracts.Kind, action func(context.Context, contracts.Kind, uuid.UUID) (service.SessionView, error)) sessionFunc {
	return func(ctx context.Context, id uuid.UUID) (service.SessionView, error) {
		return action(ctx, kind, id)
	}
}

func (s *Server) sessionAction(w http.ResponseWriter, r *http.Request, status int, action sessionFunc) {
	id, ok := parseUUID(w, chi.URLParam(r, "sessionID"), "session_id")
	if !ok {
		return
	}
	session, err := action(r.Context(), id)
	if err != nil {
		writeServiceError(w, s.log, err)
		return
	}
	writeJSON(w, status, map[string]any{"session": session})
}

// opened says where a session was opened from. A visitor id that is not a
// UUID is ignored: it only serves the usage log.
func opened(r *http.Request, tool string) service.Opened {
	visitor, err := uuid.Parse(r.Header.Get(visitorHeader))
	if err != nil {
		visitor = uuid.Nil
	}
	return service.Opened{Tool: tool, VisitorID: visitor}
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("request body is not valid JSON for this endpoint")
	}
	return nil
}

func parseUUID(w http.ResponseWriter, raw, field string) (uuid.UUID, bool) {
	id, err := uuid.Parse(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_"+field, field+" must be a UUID")
		return uuid.Nil, false
	}
	return id, true
}
