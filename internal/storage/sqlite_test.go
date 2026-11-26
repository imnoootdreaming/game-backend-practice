package storage

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"game-backend-practice/internal/protocol"
)

// newTestStore 在临时目录创建 SQLite 战绩库，并在测试结束时自动关闭。
func newTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "results.db"))
	if err != nil {
		t.Fatalf("NewSQLiteStore() error = %v", err)
	}
	t.Cleanup(func() {
		_ = store.Close()
	})
	return store
}

// sampleResult 返回一份可写入的战绩样本，避免每个用例重复构造字段。
func sampleResult() protocol.GameResult {
	return protocol.GameResult{
		RoomID:    "room-1",
		RequestID: "req-1",
		WinnerID:  "p1",
		Scores:    map[string]int32{"p1": 2, "p2": 0},
		EndedAt:   1700000000,
	}
}

// TestSQLiteStoreSaveAndGet 验证正常路径：写入后按 requestID 能读回完整战绩。
func TestSQLiteStoreSaveAndGet(t *testing.T) {
	store := newTestStore(t)
	want := sampleResult()
	if err := store.Save(context.Background(), want); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	got, err := store.Get(context.Background(), want.RequestID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got.RoomID != want.RoomID || got.RequestID != want.RequestID || got.WinnerID != want.WinnerID || got.EndedAt != want.EndedAt {
		t.Fatalf("Get() = %+v, want %+v", got, want)
	}
	if len(got.Scores) != len(want.Scores) {
		t.Fatalf("scores length = %d, want %d", len(got.Scores), len(want.Scores))
	}
	for id, score := range want.Scores {
		if got.Scores[id] != score {
			t.Fatalf("scores[%s] = %d, want %d", id, got.Scores[id], score)
		}
	}
}

// TestSQLiteStoreListByRoom 验证查询路径：按房间能读出该房间全部战绩。
func TestSQLiteStoreListByRoom(t *testing.T) {
	store := newTestStore(t)
	first := sampleResult()
	second := sampleResult()
	second.RequestID = "req-2"
	second.RoomID = "room-1"
	second.WinnerID = "p2"
	second.EndedAt = 1700000001
	other := sampleResult()
	other.RequestID = "req-3"
	other.RoomID = "room-2"

	for _, result := range []protocol.GameResult{first, second, other} {
		if err := store.Save(context.Background(), result); err != nil {
			t.Fatalf("Save(%s) error = %v", result.RequestID, err)
		}
	}

	got, err := store.ListByRoom(context.Background(), "room-1")
	if err != nil {
		t.Fatalf("ListByRoom() error = %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(ListByRoom()) = %d, want 2", len(got))
	}
	if got[0].RequestID != "req-1" || got[1].RequestID != "req-2" {
		t.Fatalf("results order = %s,%s, want req-1,req-2", got[0].RequestID, got[1].RequestID)
	}
}

// TestSQLiteStoreDuplicateRequestIDIsIdempotent 验证幂等：同一 requestID 重复写不会覆盖原战绩。
func TestSQLiteStoreDuplicateRequestIDIsIdempotent(t *testing.T) {
	store := newTestStore(t)
	want := sampleResult()
	if err := store.Save(context.Background(), want); err != nil {
		t.Fatalf("first Save() error = %v", err)
	}

	duplicate := sampleResult()
	duplicate.WinnerID = "p2"
	duplicate.Scores = map[string]int32{"p2": 99}
	if err := store.Save(context.Background(), duplicate); err != nil {
		t.Fatalf("duplicate Save() error = %v", err)
	}

	got, err := store.Get(context.Background(), want.RequestID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got.WinnerID != want.WinnerID {
		t.Fatalf("WinnerID = %q, want %q", got.WinnerID, want.WinnerID)
	}
	results, err := store.ListByRoom(context.Background(), want.RoomID)
	if err != nil {
		t.Fatalf("ListByRoom() error = %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
}

// TestSQLiteStorePersistsAfterReopen 验证边界：连接关闭再打开后数据仍在。
func TestSQLiteStorePersistsAfterReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.db")
	first, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("first NewSQLiteStore() error = %v", err)
	}
	want := sampleResult()
	if err := first.Save(context.Background(), want); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	second, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("second NewSQLiteStore() error = %v", err)
	}
	defer second.Close()

	got, err := second.Get(context.Background(), want.RequestID)
	if err != nil {
		t.Fatalf("Get() after reopen error = %v", err)
	}
	if got.RequestID != want.RequestID || got.WinnerID != want.WinnerID {
		t.Fatalf("Get() after reopen = %+v, want %+v", got, want)
	}
}

// TestSQLiteStoreRejectsEmptyResult 验证错误路径：空战绩、缺 requestID/roomID/scores 都被拒绝。
func TestSQLiteStoreRejectsEmptyResult(t *testing.T) {
	store := newTestStore(t)
	tests := []struct {
		name   string              // 用例名
		result protocol.GameResult // 待保存战绩
	}{
		{"zero value", protocol.GameResult{}},
		{"missing room id", protocol.GameResult{RequestID: "req-1", WinnerID: "p1", Scores: map[string]int32{"p1": 1}, EndedAt: time.Now().Unix()}},
		{"missing request id", protocol.GameResult{RoomID: "room-1", WinnerID: "p1", Scores: map[string]int32{"p1": 1}, EndedAt: time.Now().Unix()}},
		{"empty scores", protocol.GameResult{RoomID: "room-1", RequestID: "req-1", WinnerID: "p1", EndedAt: time.Now().Unix()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := store.Save(context.Background(), tt.result); err == nil {
				t.Fatal("Save() error = nil, want rejection")
			}
		})
	}
}

// TestSQLiteStoreGetMissing 验证错误路径：查询不存在的 requestID 返回 ErrNotFound。
func TestSQLiteStoreGetMissing(t *testing.T) {
	store := newTestStore(t)
	_, err := store.Get(context.Background(), "missing")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want ErrNotFound", err)
	}
}
