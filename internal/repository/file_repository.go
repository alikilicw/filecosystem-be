package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/alikilicw/filecosystem-be/internal/db"
	"github.com/alikilicw/filecosystem-be/internal/domain"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// IDs are stored as strings so documents stay readable in Compass and avoid
// Binary UUID subtype mismatches across driver versions.
type fileDocument struct {
	ID           string               `bson:"_id"`
	OriginalName string               `bson:"original_name"`
	StorageKey   string               `bson:"storage_key"`
	MimeType     string               `bson:"mime_type"`
	SizeBytes    int64                `bson:"size_bytes"`
	Kind         contracts.Kind       `bson:"kind"`
	Status       contracts.FileStatus `bson:"status"`
	CreatedAt    time.Time            `bson:"created_at"`
	UpdatedAt    time.Time            `bson:"updated_at"`
	ExpiresAt    time.Time            `bson:"expires_at"`
}

type FileRepository struct {
	files    *mongo.Collection
	jobs     *mongo.Collection
	sessions *mongo.Collection
}

func NewFileRepository(client *db.Client) *FileRepository {
	return &FileRepository{
		files:    client.Collection(db.CollectionFiles),
		jobs:     client.Collection(db.CollectionJobs),
		sessions: client.Collection(db.CollectionSessions),
	}
}

func (r *FileRepository) Create(ctx context.Context, f domain.File) error {
	if _, err := r.files.InsertOne(ctx, toFileDocument(f)); err != nil {
		return fmt.Errorf("insert file: %w", err)
	}
	return nil
}

// Get reads a file that has not expired; an expired one is gone as far as
// anyone asking is concerned, whether or not it has been deleted yet.
func (r *FileRepository) Get(ctx context.Context, id uuid.UUID) (domain.File, error) {
	var doc fileDocument
	err := r.files.FindOne(ctx, bson.M{"_id": id.String(), "expires_at": alive(time.Now().UTC())}).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return domain.File{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.File{}, fmt.Errorf("select file: %w", err)
	}
	return fromFileDocument(doc)
}

// Names reads the original names of ids. A file that is not there has none.
func (r *FileRepository) Names(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]string, error) {
	cur, err := r.files.Find(ctx,
		bson.M{"_id": bson.M{"$in": idStrings(ids)}},
		options.Find().SetProjection(bson.M{"original_name": 1}),
	)
	if err != nil {
		return nil, fmt.Errorf("select file names: %w", err)
	}
	var docs []struct {
		ID   string `bson:"_id"`
		Name string `bson:"original_name"`
	}
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("read file names: %w", err)
	}
	out := make(map[uuid.UUID]string, len(docs))
	for _, d := range docs {
		id, err := uuid.Parse(d.ID)
		if err != nil {
			return nil, fmt.Errorf("file id %q: %w", d.ID, err)
		}
		out[id] = d.Name
	}
	return out, nil
}

// MarkReady moves a file out of pending and reports whether this call is the one
// that did it. The guard makes a duplicate complete request cheap and keeps the
// timestamps honest when a client reports the same upload twice.
func (r *FileRepository) MarkReady(ctx context.Context, id uuid.UUID) (bool, error) {
	now := time.Now().UTC()
	res, err := r.files.UpdateOne(ctx,
		bson.M{"_id": id.String(), "status": contracts.FileStatusPending, "expires_at": alive(now)},
		bson.M{"$set": bson.M{
			"status":     contracts.FileStatusReady,
			"updated_at": now,
		}},
	)
	if err != nil {
		return false, fmt.Errorf("mark file ready: %w", err)
	}
	return res.MatchedCount == 1, nil
}

func toFileDocument(f domain.File) fileDocument {
	return fileDocument{
		ID:           f.ID.String(),
		OriginalName: f.OriginalName,
		StorageKey:   f.StorageKey,
		MimeType:     f.MimeType,
		SizeBytes:    f.SizeBytes,
		Kind:         f.Kind,
		Status:       f.Status,
		CreatedAt:    f.CreatedAt,
		UpdatedAt:    f.UpdatedAt,
		ExpiresAt:    f.ExpiresAt,
	}
}

func fromFileDocument(doc fileDocument) (domain.File, error) {
	id, err := uuid.Parse(doc.ID)
	if err != nil {
		return domain.File{}, fmt.Errorf("parse file id: %w", err)
	}
	return domain.File{
		ID:           id,
		OriginalName: doc.OriginalName,
		StorageKey:   doc.StorageKey,
		MimeType:     doc.MimeType,
		SizeBytes:    doc.SizeBytes,
		Kind:         doc.Kind,
		Status:       doc.Status,
		CreatedAt:    doc.CreatedAt,
		UpdatedAt:    doc.UpdatedAt,
		ExpiresAt:    doc.ExpiresAt,
	}, nil
}
