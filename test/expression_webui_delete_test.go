package test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"MaiGo/internal/chat/replyer/expressionvector"
	"MaiGo/internal/learners"
)

func newExpressionTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&learners.Expression{}); err != nil {
		t.Fatalf("migrate expressions: %v", err)
	}
	return db
}

func newExpressionTestStore(t *testing.T) (*gorm.DB, *expressionvector.PersistentExpressionVectorStore, learners.WebUIStore) {
	t.Helper()
	db := newExpressionTestDB(t)
	vectors, err := expressionvector.NewPersistentExpressionVectorStore(filepath.Join(t.TempDir(), "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	return db, vectors, learners.NewGORMWebUIStore(db, vectors)
}

func seedExpression(t *testing.T, db *gorm.DB, vectors *expressionvector.PersistentExpressionVectorStore, id uint, sessionID string) {
	t.Helper()
	now := time.Now()
	var session *string
	if sessionID != "" {
		value := sessionID
		session = &value
	}
	row := learners.Expression{
		ID:             id,
		Situation:      "situation",
		Style:          "style",
		ContentList:    "[]",
		LastActiveTime: now,
		CreateTime:     now,
		SessionID:      session,
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatalf("seed expression %d: %v", id, err)
	}
	expressionvector.UpsertExpressionVector(vectors, expressionvector.ExpressionVectorMetadata{
		ID:        id,
		Situation: "situation",
		Style:     "style",
	}, []float32{1, 0})
}

func expressionVectorIDs(vectors expressionvector.ExpressionVectorStore) map[uint]struct{} {
	hits := vectors.Scored([]float32{1, 0}, expressionvector.ExpressionVectorFilter{IncludeGlobal: true})
	ids := make(map[uint]struct{}, len(hits))
	for _, hit := range hits {
		ids[hit.ID] = struct{}{}
	}
	return ids
}

func TestWebUIExpressionDeleteRemovesVectors(t *testing.T) {
	db, vectors, store := newExpressionTestStore(t)
	seedExpression(t, db, vectors, 1, "")
	seedExpression(t, db, vectors, 2, "")

	deleted, err := store.DeleteExpressionRows(context.Background(), []uint{1})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	assertExpressionVectorIDs(t, expressionVectorIDs(vectors), 2)
}

func TestWebUIExpressionClearRemovesVectors(t *testing.T) {
	db, vectors, store := newExpressionTestStore(t)
	seedExpression(t, db, vectors, 1, "session-a")
	seedExpression(t, db, vectors, 2, "session-a")
	seedExpression(t, db, vectors, 3, "session-b")

	deleted, err := store.ClearExpressionsBySession(context.Background(), "session-a")
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("deleted = %d, want 2", deleted)
	}
	assertExpressionVectorIDs(t, expressionVectorIDs(vectors), 3)
}

func TestWebUIExpressionReviewRejectRemovesVectors(t *testing.T) {
	db, vectors, store := newExpressionTestStore(t)
	seedExpression(t, db, vectors, 1, "")
	seedExpression(t, db, vectors, 2, "")

	results := store.BatchReviewExpressions(context.Background(), []learners.ReviewBatchItem{
		{ID: 1, Approved: false},
		{ID: 2, Approved: true},
	})
	for _, result := range results {
		if !result.Success {
			t.Fatalf("review %d failed: %s", result.ID, result.Message)
		}
	}
	assertExpressionVectorIDs(t, expressionVectorIDs(vectors), 2)
	if err := db.First(&learners.Expression{}, 1).Error; err == nil {
		t.Fatal("rejected expression row still exists")
	}
}
