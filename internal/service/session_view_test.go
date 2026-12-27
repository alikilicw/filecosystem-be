package service

import (
	"slices"
	"testing"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/domain"
	"github.com/google/uuid"
)

func TestSourceIDs(t *testing.T) {
	a, b, signature, undone := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	pages := func(ids ...uuid.UUID) domain.Job {
		var j domain.Job
		for _, id := range ids {
			j.Pages = append(j.Pages, contracts.PageInfo{File: id.String()})
		}
		return j
	}
	// The order is the session's, not the pages'; an image signed with and a
	// file whose adding was undone have no pages in the chain.
	session := domain.Session{FileID: a, FileIDs: []uuid.UUID{a, signature, undone, b}}

	got := sourceIDs(session, []domain.Job{pages(b, a), pages(b)})
	if !slices.Equal(got, []uuid.UUID{a, b}) {
		t.Errorf("got %v, want a then b, a having been removed since", got)
	}
	// Versions made before pages were labelled.
	if got := sourceIDs(session, []domain.Job{{Pages: []contracts.PageInfo{{}}}}); got != nil {
		t.Errorf("got %v for pages without a file", got)
	}
}
