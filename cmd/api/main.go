package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/config"
	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/db"
	"github.com/alikilicw/filecosystem-be/internal/httpapi"
	"github.com/alikilicw/filecosystem-be/internal/queue"
	"github.com/alikilicw/filecosystem-be/internal/repository"
	"github.com/alikilicw/filecosystem-be/internal/service"
	"github.com/alikilicw/filecosystem-be/internal/storage"
)

const (
	cleanupInterval = time.Minute
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	if err := run(log); err != nil {
		log.Error("api terminated", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mongo, err := db.Connect(ctx, cfg.MongoURI, cfg.MongoDatabase, log)
	if err != nil {
		return err
	}
	defer func() {
		disconnectCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mongo.Close(disconnectCtx)
	}()

	if err := db.EnsureIndexes(ctx, mongo, log); err != nil {
		return err
	}

	store := storage.New(cfg.S3)
	if err := store.EnsureBucket(ctx); err != nil {
		return err
	}

	fileRepo := repository.NewFileRepository(mongo)
	jobRepo := repository.NewJobRepository(mongo)
	sessionRepo := repository.NewSessionRepository(mongo)

	expiry := service.NewExpiry(fileRepo, store, log, cfg.FileIdleTTL, cfg.FileMaxAge, cfg.UploadTTL)

	broker := queue.New(cfg.RabbitURL, log)
	usage := service.NewUsage(repository.NewUsageRepository(mongo), log, cfg.UsageTTL)
	sessionService := service.NewSessionService(fileRepo, sessionRepo, jobRepo, broker, store, expiry, usage, log)
	broker.RegisterConsumer(contracts.QueueJobResults, 16, 4, service.NewResultConsumer(sessionService, log).Handle)
	if err := broker.Start(ctx); err != nil {
		return err
	}
	defer broker.Close()

	fileService := service.NewFileService(fileRepo, store, log, cfg.MaxUploadBytes, expiry, cfg.UploadTTL)

	go runCleanup(ctx, expiry, log)

	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           httpapi.NewServer(cfg, log, fileService, sessionService, broker, mongo).Handler(ctx),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      3 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("api listening", "addr", cfg.HTTPAddr, "env", cfg.Env)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		log.Info("shutdown signal received")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	return server.Shutdown(shutdownCtx)
}

// runCleanup deletes files whose time is up, along with everything made from
// them, and uploads the direct-to-S3 handshake never finished. It starts with
// a sweep, for whatever expired while the API was down.
func runCleanup(ctx context.Context, expiry *service.Expiry, log *slog.Logger) {
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()

	for {
		deleted, err := expiry.Sweep(ctx)
		if err != nil && ctx.Err() == nil {
			log.Error("expiry cleanup failed", "error", err)
		}
		if deleted > 0 {
			log.Info("expired files deleted", "count", deleted)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
