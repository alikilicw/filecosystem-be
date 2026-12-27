package repository

import (
	"context"
	"io"
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/db"
	"github.com/alikilicw/filecosystem-be/internal/domain"
	"github.com/google/uuid"
)

// These run against a real MongoDB, in a database of their own that is
// dropped afterwards:
//
//	TEST_MONGO_URI=mongodb://localhost:27017 go test ./internal/repository
func testClient(t *testing.T) *db.Client {
	t.Helper()
	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Skip("TEST_MONGO_URI is not set")
	}
	ctx := context.Background()
	client, err := db.Connect(ctx, uri, "test_"+uuid.NewString()[:8], slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = client.Database().Drop(ctx)
		_ = client.Close(ctx)
	})
	return client
}

func addFile(t *testing.T, r *FileRepository, age, left time.Duration, status contracts.FileStatus) uuid.UUID {
	t.Helper()
	now := time.Now().UTC()
	f := domain.File{
		ID: uuid.New(), StorageKey: "uploads/x", Status: status,
		CreatedAt: now.Add(-age), UpdatedAt: now.Add(-age), ExpiresAt: now.Add(left),
	}
	if err := r.Create(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	return f.ID
}

func TestTouchExtendsUpToTheLimit(t *testing.T) {
	ctx, r := context.Background(), NewFileRepository(testClient(t))
	for _, tc := range []struct {
		name      string
		age, want time.Duration
	}{
		{"a new file gets the whole idle period", time.Minute, time.Hour},
		{"an old one only what is left of its day", 23*time.Hour + 30*time.Minute, 30 * time.Minute},
	} {
		id := addFile(t, r, tc.age, time.Minute, contracts.FileStatusReady)
		if ok, err := r.Touch(ctx, id, nil, time.Hour, 24*time.Hour); err != nil || !ok {
			t.Fatalf("%s: %v, %v", tc.name, ok, err)
		}
		f, err := r.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if diff := time.Until(f.ExpiresAt) - tc.want; diff.Abs() > 5*time.Second {
			t.Errorf("%s: off by %v", tc.name, diff)
		}
	}
}

func TestExpiryIsFinal(t *testing.T) {
	ctx, r := context.Background(), NewFileRepository(testClient(t))
	id := addFile(t, r, time.Hour, -time.Second, contracts.FileStatusPending)
	if _, err := r.Get(ctx, id); err != domain.ErrNotFound {
		t.Errorf("Get = %v", err)
	}
	if ok, _ := r.Touch(ctx, id, nil, time.Hour, 24*time.Hour); ok {
		t.Error("Touch revived it")
	}
	if ok, _ := r.MarkReady(ctx, id); ok {
		t.Error("MarkReady accepted it")
	}
}

func TestExpireAbandonedLeavesFinishedUploads(t *testing.T) {
	ctx, r := context.Background(), NewFileRepository(testClient(t))
	pending := addFile(t, r, time.Hour, time.Hour, contracts.FileStatusPending)
	ready := addFile(t, r, time.Hour, time.Hour, contracts.FileStatusReady)
	if _, err := r.ExpireAbandoned(ctx, time.Now().UTC().Add(-30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get(ctx, pending); err != domain.ErrNotFound {
		t.Error("the abandoned upload is still there")
	}
	if _, err := r.Get(ctx, ready); err != nil {
		t.Error("the finished upload is gone")
	}
}

func TestUnlinkRemembersSessionsBetweenAttempts(t *testing.T) {
	client := testClient(t)
	ctx, r := context.Background(), NewFileRepository(client)
	sessions, jobs := NewSessionRepository(client), NewJobRepository(client)
	id := addFile(t, r, time.Hour, -time.Second, contracts.FileStatusReady)
	session := uuid.New()
	if err := sessions.Create(ctx, domain.Session{ID: session, FileID: id}); err != nil {
		t.Fatal(err)
	}
	if err := jobs.Create(ctx, domain.Job{ID: uuid.New(), FileID: id, SessionID: session}); err != nil {
		t.Fatal(err)
	}
	for attempt := range 2 {
		got, err := r.Unlink(ctx, id.String())
		if err != nil || !slices.Equal(got, []string{session.String()}) {
			t.Fatalf("attempt %d: %v, %v", attempt, got, err)
		}
	}
	if _, err := sessions.Get(ctx, session); err != domain.ErrNotFound {
		t.Error("the session is still there")
	}
	if err := r.Delete(ctx, id.String()); err != nil {
		t.Fatal(err)
	}
	if left, _ := r.ListExpired(ctx, "", 10); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

func TestNames(t *testing.T) {
	r := NewFileRepository(testClient(t))
	ctx := context.Background()
	now := time.Now().UTC()
	f := domain.File{
		ID: uuid.New(), OriginalName: "invoice.pdf", StorageKey: "uploads/x", Status: contracts.FileStatusReady,
		CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	if err := r.Create(ctx, f); err != nil {
		t.Fatal(err)
	}
	gone := uuid.New()
	got, err := r.Names(ctx, []uuid.UUID{f.ID, gone})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[f.ID] != "invoice.pdf" {
		t.Fatalf("got %v", got)
	}
}
