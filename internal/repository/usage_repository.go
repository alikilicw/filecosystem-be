package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/db"
	"github.com/alikilicw/filecosystem-be/internal/domain"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type usageDocument struct {
	ID string `bson:"_id"`
	// UserID is null until there are accounts.
	UserID    *string         `bson:"user_id"`
	VisitorID string          `bson:"visitor_id,omitempty"`
	Kind      contracts.Kind  `bson:"kind"`
	StartedAt time.Time       `bson:"started_at"`
	ExpiresAt time.Time       `bson:"expires_at"`
	Events    []usageEventDoc `bson:"events"`
}

type usageEventDoc struct {
	Group      string           `bson:"group"`
	Tool       string           `bson:"tool"`
	Operations []string         `bson:"operations"`
	Status     contracts.Status `bson:"status"`
	Code       string           `bson:"code,omitempty"`
	At         time.Time        `bson:"at"`
}

// UsageRepository stores the usage log, which outlives the files, sessions
// and jobs it is about.
type UsageRepository struct {
	usage *mongo.Collection
}

func NewUsageRepository(client *db.Client) *UsageRepository {
	return &UsageRepository{usage: client.Collection(db.CollectionUsage)}
}

func (r *UsageRepository) Create(ctx context.Context, u domain.UsageSession) error {
	doc := usageDocument{
		ID:        u.ID.String(),
		Kind:      u.Kind,
		StartedAt: u.StartedAt,
		ExpiresAt: u.ExpiresAt,
		Events:    []usageEventDoc{},
	}
	if u.VisitorID != uuid.Nil {
		doc.VisitorID = u.VisitorID.String()
	}
	if _, err := r.usage.InsertOne(ctx, doc); err != nil {
		return fmt.Errorf("insert usage record: %w", err)
	}
	return nil
}

// AddEvent appends one finished job to a session's record.
func (r *UsageRepository) AddEvent(ctx context.Context, id uuid.UUID, e domain.UsageEvent) error {
	event := usageEventDoc{
		Group: e.Group, Tool: e.Tool, Operations: e.Operations,
		Status: e.Status, Code: e.Code, At: e.At,
	}
	_, err := r.usage.UpdateOne(ctx, bson.M{"_id": id.String()}, bson.M{"$push": bson.M{"events": event}})
	if err != nil {
		return fmt.Errorf("add usage event: %w", err)
	}
	return nil
}
