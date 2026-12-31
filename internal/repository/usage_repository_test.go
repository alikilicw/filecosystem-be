package repository

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/db"
	"github.com/alikilicw/filecosystem-be/internal/domain"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestUsageOutlivesItsFile(t *testing.T) {
	client := testClient(t)
	ctx := context.Background()
	if err := db.EnsureIndexes(ctx, client, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	files, jobs, usage := NewFileRepository(client), NewJobRepository(client), NewUsageRepository(client)

	now := time.Now().UTC()
	fileID := addFile(t, files, time.Hour, -time.Second, contracts.FileStatusReady)
	job := domain.Job{
		ID: uuid.New(), FileID: fileID, SessionID: uuid.New(), UsageID: uuid.New(), Status: contracts.StatusQueued,
		Usage: domain.JobUsage{Group: "organize", Tool: "organize", Operations: []string{"remove_pages", "rotate"}},
	}
	if err := usage.Create(ctx, domain.UsageSession{ID: job.UsageID, Kind: contracts.KindDocument, StartedAt: now, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Create(ctx, job); err != nil {
		t.Fatal(err)
	}

	result := contracts.JobResult{JobID: job.ID.String(), Status: contracts.StatusSucceeded}
	done, ok, err := jobs.ApplyResult(ctx, result)
	if err != nil || !ok {
		t.Fatalf("ApplyResult = %v, %v", ok, err)
	}
	if err := usage.AddEvent(ctx, done.UsageID, domain.UsageEvent{JobUsage: done.Usage, Status: done.Status, At: now}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := jobs.ApplyResult(ctx, result); ok {
		t.Error("a repeated result would be logged twice")
	}
	if _, err := files.Unlink(ctx, fileID.String()); err != nil {
		t.Fatal(err)
	}

	var doc usageDocument
	if err := client.Collection(db.CollectionUsage).FindOne(ctx, bson.M{"_id": job.UsageID.String()}).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Events) != 1 || doc.Events[0].Tool != "organize" || !slices.Equal(doc.Events[0].Operations, []string{"remove_pages", "rotate"}) {
		t.Errorf("events %+v", doc.Events)
	}
}
