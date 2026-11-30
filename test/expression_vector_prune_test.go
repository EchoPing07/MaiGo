package test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"MaiGo/internal/chat/replyer/expressionvector"
)

type fixedExpressionEmbedder struct{}

func (fixedExpressionEmbedder) EmbedText(context.Context, string) ([]float32, error) {
	return []float32{1, 0}, nil
}

type fakeExpressionVectorPort struct {
	store expressionvector.ExpressionVectorStore
	rows  []expressionvector.Record
}

func (p *fakeExpressionVectorPort) ExpressionVectors() expressionvector.ExpressionVectorStore {
	return p.store
}

func (p *fakeExpressionVectorPort) Embedder() expressionvector.TextEmbedder {
	return fixedExpressionEmbedder{}
}

func (p *fakeExpressionVectorPort) Settings() expressionvector.Settings {
	return expressionvector.Settings{UseVectorExpression: true}
}

func (p *fakeExpressionVectorPort) ListExpressions(_ context.Context, offset, limit int) ([]expressionvector.Record, int, error) {
	if offset >= len(p.rows) {
		return nil, len(p.rows), nil
	}
	end := offset + limit
	if end > len(p.rows) {
		end = len(p.rows)
	}
	return p.rows[offset:end], len(p.rows), nil
}

func (p *fakeExpressionVectorPort) EnablePersistentExpressionVectors(string) (*expressionvector.PersistentExpressionVectorStore, error) {
	return nil, nil
}

func (p *fakeExpressionVectorPort) BeginExpressionVectorSync()            {}
func (p *fakeExpressionVectorPort) FinishExpressionVectorSync(error)      {}
func (p *fakeExpressionVectorPort) RecordExpressionVectorSyncError(error) {}
func (p *fakeExpressionVectorPort) ClearExpressionVectorSyncError()       {}

func upsertTestExpression(t *testing.T, store *expressionvector.PersistentExpressionVectorStore, id uint, situation, style string, vector []float32) {
	t.Helper()
	expressionvector.UpsertExpressionVector(store, expressionvector.ExpressionVectorMetadata{
		ID:        id,
		Situation: situation,
		Style:     style,
	}, vector)
}

func reloadExpressionVectorIDs(t *testing.T, path string) map[uint]struct{} {
	t.Helper()
	store, err := expressionvector.NewPersistentExpressionVectorStore(path)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	hits := store.Scored([]float32{1, 0}, expressionvector.ExpressionVectorFilter{IncludeGlobal: true})
	ids := make(map[uint]struct{}, len(hits))
	for _, hit := range hits {
		ids[hit.ID] = struct{}{}
	}
	return ids
}

func assertExpressionVectorIDs(t *testing.T, got map[uint]struct{}, want ...uint) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("index ids = %v, want %v", got, want)
	}
	for _, id := range want {
		if _, ok := got[id]; !ok {
			t.Fatalf("index ids = %v, missing %d", got, id)
		}
	}
}

func TestPersistentExpressionVectorPruneRemovesGhosts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.json")
	store, err := expressionvector.NewPersistentExpressionVectorStore(path)
	if err != nil {
		t.Fatal(err)
	}
	upsertTestExpression(t, store, 1, "s1", "y1", []float32{1, 0})
	upsertTestExpression(t, store, 2, "s2", "y2", []float32{0, 1})
	upsertTestExpression(t, store, 3, "s3", "y3", []float32{1, 1})

	fingerprints := map[uint]string{
		1: expressionvector.ExpressionFingerprint(1, "s1", "y1"),
		3: expressionvector.ExpressionFingerprint(3, "s3", "y3"),
	}
	removed, err := store.PruneExpressionVectorIndex(fingerprints)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if store.Len() != 2 {
		t.Fatalf("store.Len() = %d, want 2", store.Len())
	}
	assertExpressionVectorIDs(t, reloadExpressionVectorIDs(t, path), 1, 3)
}

func TestPersistentExpressionVectorPruneRemovesChangedFingerprint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.json")
	store, err := expressionvector.NewPersistentExpressionVectorStore(path)
	if err != nil {
		t.Fatal(err)
	}
	upsertTestExpression(t, store, 1, "old", "y1", []float32{1, 0})

	if _, err := store.PruneExpressionVectorIndex(map[uint]string{
		1: expressionvector.ExpressionFingerprint(1, "new", "y1"),
	}); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if store.Len() != 0 {
		t.Fatalf("store.Len() = %d, want 0", store.Len())
	}
	assertExpressionVectorIDs(t, reloadExpressionVectorIDs(t, path))
}

func TestPersistentExpressionVectorRemoveManyPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.json")
	store, err := expressionvector.NewPersistentExpressionVectorStore(path)
	if err != nil {
		t.Fatal(err)
	}
	upsertTestExpression(t, store, 1, "s1", "y1", []float32{1, 0})
	upsertTestExpression(t, store, 2, "s2", "y2", []float32{0, 1})
	upsertTestExpression(t, store, 3, "s3", "y3", []float32{1, 1})

	store.RemoveMany([]uint{2, 2})
	if store.Len() != 2 {
		t.Fatalf("store.Len() = %d, want 2", store.Len())
	}
	assertExpressionVectorIDs(t, reloadExpressionVectorIDs(t, path), 1, 3)
}

func TestExpressionBackfillBatchPrunesGhosts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.json")
	store, err := expressionvector.NewPersistentExpressionVectorStore(path)
	if err != nil {
		t.Fatal(err)
	}
	upsertTestExpression(t, store, 1, "s1", "y1", []float32{1, 0})
	upsertTestExpression(t, store, 2, "s2", "y2", []float32{0, 1})

	profile := expressionvector.ExpressionEmbeddingProfile{
		Marker:    "test-profile",
		ModelName: "test-model",
		Dimension: 2,
	}
	if _, err := store.ApplyExpressionBackfillBatch(profile, nil, nil, map[uint]string{
		1: expressionvector.ExpressionFingerprint(1, "s1", "y1"),
	}, time.Now()); err != nil {
		t.Fatalf("apply batch: %v", err)
	}
	if store.Len() != 1 {
		t.Fatalf("store.Len() = %d, want 1", store.Len())
	}
	assertExpressionVectorIDs(t, reloadExpressionVectorIDs(t, path), 1)
}

func TestBackfillExpressionVectorIndexPrunesDeletedRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.json")
	store, err := expressionvector.NewPersistentExpressionVectorStore(path)
	if err != nil {
		t.Fatal(err)
	}
	upsertTestExpression(t, store, 99, "ghost", "y", []float32{0, 1})

	port := &fakeExpressionVectorPort{
		store: store,
		rows: []expressionvector.Record{
			{ID: 1, Situation: "s1", Style: "y1"},
		},
	}
	if _, err := expressionvector.BackfillExpressionVectorIndex(context.Background(), port); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if store.Len() != 1 {
		t.Fatalf("store.Len() = %d, want 1", store.Len())
	}
	assertExpressionVectorIDs(t, reloadExpressionVectorIDs(t, path), 1)
}
