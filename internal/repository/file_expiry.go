package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/alikilicw/filecosystem-be/internal/contracts"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// ExpiredFile is a file whose time is up and whose objects may still exist.
type ExpiredFile struct {
	ID         string
	StorageKey string
}

// alive matches files that have not expired. Expiry is final: every update
// that would extend a file or make it usable carries this filter, so once a
// file is expired nothing can bring it back while it is being deleted.
func alive(now time.Time) bson.M { return bson.M{"$gt": now} }

// Touch gives the files another idle period from now, but never past maxAge
// after they were created. It reports whether first is still alive; the
// others may have reached their own limit without ending the session.
func (r *FileRepository) Touch(ctx context.Context, first uuid.UUID, others []uuid.UUID, idle, maxAge time.Duration) (bool, error) {
	now := time.Now().UTC()
	extend := bson.A{bson.M{"$set": bson.M{
		"expires_at": bson.M{"$min": bson.A{
			now.Add(idle),
			bson.M{"$add": bson.A{"$created_at", maxAge.Milliseconds()}},
		}},
	}}}

	res, err := r.files.UpdateOne(ctx, bson.M{"_id": first.String(), "expires_at": alive(now)}, extend)
	if err != nil {
		return false, fmt.Errorf("extend file: %w", err)
	}
	if res.MatchedCount == 0 {
		return false, nil
	}
	if len(others) > 0 {
		filter := bson.M{"_id": bson.M{"$in": idStrings(others)}, "expires_at": alive(now)}
		if _, err := r.files.UpdateMany(ctx, filter, extend); err != nil {
			return false, fmt.Errorf("extend files: %w", err)
		}
	}
	return true, nil
}

// Expire ends the files now. They stop being readable at once; their objects
// go when they are purged.
func (r *FileRepository) Expire(ctx context.Context, ids []uuid.UUID) error {
	now := time.Now().UTC()
	_, err := r.files.UpdateMany(ctx,
		bson.M{"_id": bson.M{"$in": idStrings(ids)}, "expires_at": alive(now)},
		bson.M{"$set": bson.M{"expires_at": now}},
	)
	if err != nil {
		return fmt.Errorf("expire files: %w", err)
	}
	return nil
}

// ExpireAbandoned ends files still waiting for an upload that were reserved
// before cutoff: tickets the client never uploaded against, or uploaded
// against but never reported.
func (r *FileRepository) ExpireAbandoned(ctx context.Context, cutoff time.Time) (int64, error) {
	now := time.Now().UTC()
	res, err := r.files.UpdateMany(ctx,
		bson.M{
			"status":     contracts.FileStatusPending,
			"created_at": bson.M{"$lt": cutoff},
			"expires_at": alive(now),
		},
		bson.M{"$set": bson.M{"expires_at": now}},
	)
	if err != nil {
		return 0, fmt.Errorf("expire abandoned files: %w", err)
	}
	return res.ModifiedCount, nil
}

// ListExpired returns up to limit expired files with an id after the given
// one, in id order, so a caller can walk all of them without meeting a file
// it could not delete twice.
func (r *FileRepository) ListExpired(ctx context.Context, after string, limit int) ([]ExpiredFile, error) {
	filter := bson.M{
		"_id":        bson.M{"$gt": after},
		"expires_at": bson.M{"$lte": time.Now().UTC()},
	}
	opts := options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(int64(limit))
	cursor, err := r.files.Find(ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("select expired files: %w", err)
	}
	var docs []fileDocument
	if err := cursor.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("scan expired files: %w", err)
	}
	out := make([]ExpiredFile, len(docs))
	for i, doc := range docs {
		out[i] = ExpiredFile{ID: doc.ID, StorageKey: doc.StorageKey}
	}
	return out, nil
}

// Unlink deletes the sessions and jobs of an expired file and returns the id
// of every session it ever had, whose objects the caller has to delete. The
// ids are first written on the file itself, so when deleting objects fails
// the next attempt still knows them. With the jobs gone, a worker that
// finishes late finds nothing to attach its result to.
func (r *FileRepository) Unlink(ctx context.Context, fileID string) ([]string, error) {
	byFile := bson.M{"file_id": fileID}

	var sessionIDs []string
	if err := r.sessions.Distinct(ctx, "_id", byFile).Decode(&sessionIDs); err != nil {
		return nil, fmt.Errorf("select expired sessions: %w", err)
	}
	var jobSessionIDs []string
	if err := r.jobs.Distinct(ctx, "session_id", byFile).Decode(&jobSessionIDs); err != nil {
		return nil, fmt.Errorf("select sessions of expired jobs: %w", err)
	}
	found := append(append([]string{}, sessionIDs...), jobSessionIDs...)

	var doc struct {
		PurgeSessions []string `bson:"purge_sessions"`
	}
	err := r.files.FindOneAndUpdate(ctx,
		bson.M{"_id": fileID},
		bson.M{"$addToSet": bson.M{"purge_sessions": bson.M{"$each": found}}},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&doc)
	if err != nil {
		return nil, fmt.Errorf("record expired sessions: %w", err)
	}

	if _, err := r.jobs.DeleteMany(ctx, byFile); err != nil {
		return nil, fmt.Errorf("delete expired jobs: %w", err)
	}
	if _, err := r.sessions.DeleteMany(ctx, byFile); err != nil {
		return nil, fmt.Errorf("delete expired sessions: %w", err)
	}
	return doc.PurgeSessions, nil
}

// Delete drops the last trace of a file, once its objects are gone.
func (r *FileRepository) Delete(ctx context.Context, fileID string) error {
	if _, err := r.files.DeleteOne(ctx, bson.M{"_id": fileID}); err != nil {
		return fmt.Errorf("delete expired file: %w", err)
	}
	return nil
}

func idStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}
