package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/config"
	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/db"
	"github.com/alikilicw/filecosystem-be/internal/queue"
	"github.com/alikilicw/filecosystem-be/internal/service"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
)

// visitorHeader carries the random id a browser gave itself, for counting
// visitors in the usage log.
const visitorHeader = "X-Visitor-Id"

type Server struct {
	cfg      config.Config
	log      *slog.Logger
	files    *service.FileService
	sessions *service.SessionService
	queue    *queue.Client
	mongo    *db.Client
}

func NewServer(
	cfg config.Config,
	log *slog.Logger,
	files *service.FileService,
	sessions *service.SessionService,
	q *queue.Client,
	mongo *db.Client,
) *Server {
	return &Server{cfg: cfg, log: log, files: files, sessions: sessions, queue: q, mongo: mongo}
}

// Handler builds the router. ctx bounds background work such as the rate
// limiter's cleanup loop.
func (s *Server) Handler(ctx context.Context) http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	if s.cfg.TrustProxyHeaders {
		r.Use(proxyRealIP)
	}
	r.Use(middleware.Recoverer)
	r.Use(requestLogger(s.log))
	r.Use(middleware.Timeout(2 * time.Minute))
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   splitAndTrim(s.cfg.AllowedOrigins),
		AllowedMethods:   []string{http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodOptions},
		AllowedHeaders:   []string{"Accept", "Content-Type", "X-Requested-With", visitorHeader},
		ExposedHeaders:   []string{"X-Request-Id"},
		AllowCredentials: false,
		MaxAge:           300,
	}))

	r.Get("/healthz", s.handleHealth)
	r.Get("/readyz", s.handleReady)

	// Limits sit after CORS so preflights are never counted and 429 responses
	// still carry the CORS headers the browser needs to read them.
	writeLimit := newIPRateLimiter(ctx, s.cfg.RateLimit.WritePerMinute, s.cfg.RateLimit.WriteBurst)
	readLimit := newIPRateLimiter(ctx, s.cfg.RateLimit.ReadPerMinute, s.cfg.RateLimit.ReadBurst)

	r.Route("/api/v1", func(r chi.Router) {
		r.Use(byMethod(readLimit.Middleware, writeLimit.Middleware))

		// Uploads go straight to S3: the API issues a presigned URL, the client
		// POSTs the bytes to the bucket, then reports back that it did. File
		// bytes never traverse this service.
		r.Route("/files", func(r chi.Router) {
			r.Post("/", s.handleCreateUpload)
			r.Post("/{fileID}/complete", s.handleCompleteUpload)
			r.Delete("/{fileID}", s.handleDeleteFile)
		})

		// Each file family gets its own namespace so video and document
		// endpoints can be added without reshaping the existing routes.
		// An editing session holds the versions of one upload. Only one
		// operation runs at a time; a request made while one runs gets 409.
		r.Route("/image/sessions", func(r chi.Router) {
			r.Post("/", s.handleCreateSession)
			r.Get("/{sessionID}", s.handleGetSession)
			r.Delete("/{sessionID}", s.handleDelete(contracts.KindImage))
			r.Post("/{sessionID}/edits", s.handleEditSession)
			r.Post("/{sessionID}/undo", s.handleUndoSession)
			r.Post("/{sessionID}/reset", s.handleResetSession)
			r.Get("/{sessionID}/download", s.handleDownloadSession)
		})

		// A document session is opened from one or more PDFs, joined in
		// order, and edited a page list at a time.
		r.Route("/document/sessions", func(r chi.Router) {
			r.Post("/", s.handleCreateDocumentSession)
			r.Get("/{sessionID}", s.handleGetDocumentSession)
			r.Delete("/{sessionID}", s.handleDelete(contracts.KindDocument))
			r.Post("/{sessionID}/edits", s.handleEditDocumentSession)
			r.Post("/{sessionID}/undo", s.handleUndoDocumentSession)
			r.Post("/{sessionID}/reset", s.handleResetDocumentSession)
			r.Get("/{sessionID}/download", s.handleDownloadDocumentSession)
		})

		// An audio session holds the versions of one upload, each made from
		// the original with the steps up to it.
		r.Route("/audio/sessions", func(r chi.Router) {
			r.Post("/", s.handleCreateAudioSession)
			r.Get("/{sessionID}", s.handleGetAudioSession)
			r.Delete("/{sessionID}", s.handleDelete(contracts.KindAudio))
			r.Post("/{sessionID}/edits", s.handleEditAudioSession)
			r.Post("/{sessionID}/undo", s.handleUndoAudioSession)
			r.Post("/{sessionID}/reset", s.handleResetAudioSession)
			r.Get("/{sessionID}/download", s.handleDownloadAudioSession)
		})
	})

	return r
}

// byMethod sends GET and HEAD through read and everything else through write.
func byMethod(read, write func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		readNext, writeNext := read(next), write(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				readNext.ServeHTTP(w, r)
				return
			}
			writeNext.ServeHTTP(w, r)
		})
	}
}

func requestLogger(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)

			log.Info("http request",
				"method", r.Method,
				"path", r.URL.Path,
				"client_ip", clientKey(r),
				"status", ww.Status(),
				"bytes", ww.BytesWritten(),
				"duration_ms", time.Since(start).Milliseconds(),
				"request_id", middleware.GetReqID(r.Context()),
			)
		})
	}
}

func splitAndTrim(value string) []string {
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
