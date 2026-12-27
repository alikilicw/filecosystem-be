package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/domain"
	"github.com/alikilicw/filecosystem-be/internal/repository"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// fakeFiles holds expired files and the sessions made from each.
type fakeFiles struct {
	mu       sync.Mutex
	expired  map[string]string // file id -> storage key
	sessions map[string][]string
	cutoff   time.Time
	touched  bool
}

func (f *fakeFiles) Touch(context.Context, uuid.UUID, []uuid.UUID, time.Duration, time.Duration) (bool, error) {
	return f.touched, nil
}
func (f *fakeFiles) Expire(context.Context, []uuid.UUID) error { return nil }
func (f *fakeFiles) ExpireAbandoned(_ context.Context, cutoff time.Time) (int64, error) {
	f.cutoff = cutoff
	return 0, nil
}
func (f *fakeFiles) ListExpired(_ context.Context, after string, limit int) ([]repository.ExpiredFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []repository.ExpiredFile
	for id, key := range f.expired {
		if id > after {
			out = append(out, repository.ExpiredFile{ID: id, StorageKey: key})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out[:min(limit, len(out))], nil
}
func (f *fakeFiles) Unlink(_ context.Context, id string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.expired[id]; !ok {
		return nil, mongo.ErrNoDocuments
	}
	return f.sessions[id], nil
}
func (f *fakeFiles) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.expired, id)
	return nil
}

type fakeObjects struct {
	mu       sync.Mutex
	broken   string // the key or prefix that cannot be deleted
	keys     []string
	prefixes []string
}

func (o *fakeObjects) remove(list *[]string, key string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if key == o.broken {
		return errors.New("storage is down")
	}
	*list = append(*list, key)
	return nil
}
func (o *fakeObjects) Delete(_ context.Context, key string) error { return o.remove(&o.keys, key) }
func (o *fakeObjects) DeletePrefix(_ context.Context, p string) error {
	return o.remove(&o.prefixes, p)
}

func testExpiry(f *fakeFiles, o *fakeObjects) *Expiry {
	return NewExpiry(f, o, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Hour, 24*time.Hour, 15*time.Minute)
}

func TestSweepRetriesWhatItCouldNotDelete(t *testing.T) {
	file, session := uuid.NewString(), uuid.NewString()
	other := uuid.NewString()
	files := &fakeFiles{
		expired:  map[string]string{file: "uploads/a", other: "uploads/b"},
		sessions: map[string][]string{file: {session}},
	}
	objects := &fakeObjects{broken: "sessions/" + session + "/"}
	e := testExpiry(files, objects)

	deleted, err := e.Sweep(context.Background())
	if err != nil || deleted != 1 {
		t.Fatalf("first sweep = %d, %v; want 1", deleted, err)
	}
	if _, kept := files.expired[file]; !kept {
		t.Fatal("the record of a file whose objects remain was deleted")
	}
	if slices.Contains(objects.keys, "uploads/a") {
		t.Error("the upload went before the session's objects did")
	}

	objects.broken = ""
	if deleted, err = e.Sweep(context.Background()); err != nil || deleted != 1 {
		t.Fatalf("second sweep = %d, %v; want 1", deleted, err)
	}
	if len(files.expired) != 0 {
		t.Errorf("left over: %v", files.expired)
	}
	if !slices.Contains(objects.prefixes, "sessions/"+session+"/") || !slices.Contains(objects.keys, "uploads/a") {
		t.Errorf("objects not deleted: %v %v", objects.prefixes, objects.keys)
	}
}

func TestSweepClearsMoreThanOneBatch(t *testing.T) {
	files := &fakeFiles{expired: map[string]string{}}
	for range 2*purgeBatchSize + 5 {
		files.expired[uuid.NewString()] = "uploads/x"
	}
	want := len(files.expired)
	got, err := testExpiry(files, &fakeObjects{}).Sweep(context.Background())
	if err != nil || got != want || len(files.expired) != 0 {
		t.Errorf("swept %d of %d, %d left, err %v", got, want, len(files.expired), err)
	}
}

func TestSweepGivesARunningUploadTime(t *testing.T) {
	files := &fakeFiles{}
	if _, err := testExpiry(files, &fakeObjects{}).Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if age := time.Since(files.cutoff); age < 30*time.Minute || age > 31*time.Minute {
		t.Errorf("abandoned after %v, want twice the ticket's 15m", age)
	}
}

func TestOddSessionIDNeverWidensThePrefix(t *testing.T) {
	file := uuid.NewString()
	files := &fakeFiles{expired: map[string]string{file: "uploads/a"}, sessions: map[string][]string{file: {""}}}
	objects := &fakeObjects{}
	if _, err := testExpiry(files, objects).Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(objects.prefixes) != 0 {
		t.Errorf("deleted %v", objects.prefixes)
	}
}

func TestTouchingAnExpiredFileIsNotFound(t *testing.T) {
	err := testExpiry(&fakeFiles{touched: false}, &fakeObjects{}).Touch(context.Background(), []uuid.UUID{uuid.New()})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestSessionOfKey(t *testing.T) {
	for key, want := range map[string]string{
		"sessions/abc/def/result.png": "abc",
		"uploads/abc/photo.png":       "",
		"sessions/abc":                "",
		"":                            "",
	} {
		if got := sessionOfKey(key); got != want {
			t.Errorf("sessionOfKey(%q) = %q, want %q", key, got, want)
		}
	}
}
