package httpapi

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alikilicw/filecosystem-be/internal/config"
	"github.com/google/uuid"
)

func TestBrowsersMaySendTheVisitorHeader(t *testing.T) {
	s := NewServer(config.Config{AllowedOrigins: "http://localhost:3000"}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil, nil, nil)
	r := httptest.NewRequest(http.MethodOptions, "/api/v1/document/sessions/", nil)
	r.Header.Set("Origin", "http://localhost:3000")
	r.Header.Set("Access-Control-Request-Method", http.MethodPost)
	r.Header.Set("Access-Control-Request-Headers", "content-type,x-visitor-id")
	w := httptest.NewRecorder()
	s.Handler(t.Context()).ServeHTTP(w, r)
	if got := w.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(strings.ToLower(got), "x-visitor-id") {
		t.Errorf("allowed headers: %q", got)
	}
}

func TestOpenedIgnoresABadVisitorID(t *testing.T) {
	good := uuid.New()
	for header, want := range map[string]uuid.UUID{good.String(): good, "": uuid.Nil, "me@example.com": uuid.Nil} {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set(visitorHeader, header)
		if got := opened(r, "merge"); got.VisitorID != want || got.Tool != "merge" {
			t.Errorf("%q: got %+v", header, got)
		}
	}
}

func TestToolIsOptional(t *testing.T) {
	for _, body := range []string{`{"step":{"op":"word"}}`, `{"tool":"pdf-to-word","step":{"op":"word"}}`} {
		var req editDocumentSessionRequest
		if err := decodeJSON(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)), &req); err != nil || req.Step == nil {
			t.Errorf("%s: %v", body, err)
		}
	}
}
