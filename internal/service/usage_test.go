package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/domain"
	"github.com/google/uuid"
)

func TestDocumentOperations(t *testing.T) {
	refs := func(pages ...int) []contracts.PageRef {
		out := make([]contracts.PageRef, len(pages))
		for i, p := range pages {
			out[i].Page = p
		}
		return out
	}
	turned := refs(1, 2, 3)
	turned[1].Rotate = 90
	all := refs(3, 1)
	all[0].Rotate = 180

	for _, tc := range []struct {
		name string
		step contracts.DocumentStep
		want []string
	}{
		{"extract or delete", contracts.DocumentStep{Op: contracts.DocOrganize, Pages: refs(1, 3)}, []string{"remove_pages"}},
		{"rotate", contracts.DocumentStep{Op: contracts.DocOrganize, Pages: turned}, []string{"rotate"}},
		{"reorder", contracts.DocumentStep{Op: contracts.DocOrganize, Pages: refs(2, 1, 3)}, []string{"reorder"}},
		{"same width", contracts.DocumentStep{Op: contracts.DocOrganize, Pages: refs(1, 2, 3), SameWidth: true}, []string{"same_width"}},
		{"everything", contracts.DocumentStep{Op: contracts.DocOrganize, Pages: all, SameWidth: true}, []string{"remove_pages", "rotate", "reorder", "same_width"}},
		{"another step", contracts.DocumentStep{Op: contracts.DocWatermark}, []string{"watermark"}},
	} {
		if got := documentOperations(tc.step, 3); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestEncodedOperations(t *testing.T) {
	for _, tc := range []struct {
		step      string
		converted bool
		want      []string
	}{
		{"", false, []string{"compress"}},
		{"", true, []string{"convert"}},
		{"resize", false, []string{"resize"}},
		{"resize", true, []string{"resize", "convert"}},
	} {
		if got := encodedOperations(tc.step, tc.converted); !slices.Equal(got, tc.want) {
			t.Errorf("%q, %v: got %v, want %v", tc.step, tc.converted, got, tc.want)
		}
	}
}

func TestUsageOf(t *testing.T) {
	for _, tc := range []struct {
		kind              contracts.Kind
		tool, name, group string
	}{
		{contracts.KindDocument, "extract-pages", "extract-pages", "organize"},
		{contracts.KindImage, "rotate", "rotate", "edit"},
		{contracts.KindDocument, "heic-to-jpg", "unknown", "unknown"},
		{contracts.KindAudio, "", "unknown", "unknown"},
	} {
		if got := usageOf(tc.kind, tc.tool, "source"); got.Tool != tc.name || got.Group != tc.group {
			t.Errorf("%s %q: got %+v", tc.kind, tc.tool, got)
		}
	}
}

type fakeUsage struct {
	created []domain.UsageSession
	events  []domain.UsageEvent
	err     error
}

func (f *fakeUsage) Create(ctx context.Context, u domain.UsageSession) error {
	f.created = append(f.created, u)
	return errors.Join(f.err, ctx.Err())
}

func (f *fakeUsage) AddEvent(ctx context.Context, _ uuid.UUID, e domain.UsageEvent) error {
	if ctx.Err() == nil {
		f.events = append(f.events, e)
	}
	return f.err
}

func TestUsageRecordsAfterTheClientHangsUp(t *testing.T) {
	store := &fakeUsage{}
	u := NewUsage(store, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	now := time.Now().UTC()
	job := domain.Job{UsageID: uuid.New(), CreatedAt: now, Status: contracts.StatusFailed, ErrorCode: contracts.FailWord}
	u.Start(ctx, job, uuid.Nil)
	u.Finish(ctx, job)
	u.Finish(ctx, domain.Job{Status: contracts.StatusSucceeded}) // no record

	if len(store.created) != 1 || !store.created[0].ExpiresAt.Equal(now.Add(time.Hour)) {
		t.Errorf("created %+v", store.created)
	}
	if len(store.events) != 1 || store.events[0].Code != contracts.FailWord || store.events[0].Status != contracts.StatusFailed {
		t.Errorf("events %+v", store.events)
	}
}
