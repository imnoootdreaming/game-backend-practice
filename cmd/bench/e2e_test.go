package main

import (
	"context"
	"os"
	"testing"
)

func TestRunE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("skip full e2e in short mode")
	}
	cc := os.Getenv("CC")
	if cc == "" {
		t.Fatal("CC must be set to a gcc executable for CGO SQLite in e2e")
	}

	result, err := RunE2E(context.Background(), Options{Players: 4, CC: cc})
	if err != nil {
		t.Fatalf("RunE2E() error = %v", err)
	}
	if result.RoomID == "" {
		t.Fatal("RoomID is empty")
	}
	if len(result.Snapshots) < 2 {
		t.Fatalf("snapshots = %d, want at least 2", len(result.Snapshots))
	}
	for i := 1; i < len(result.Snapshots); i++ {
		if result.Snapshots[i].Tick <= result.Snapshots[i-1].Tick {
			t.Fatalf("snapshot tick not monotonic: %d then %d", result.Snapshots[i-1].Tick, result.Snapshots[i].Tick)
		}
	}
	// 客户端尝试塞入 x/y=999，服务器快照里的坐标必须保持权威值，不能跟随伪造字段。
	for _, snap := range result.Snapshots {
		for _, p := range snap.Players {
			if p.X >= 900 || p.Y >= 900 {
				t.Fatalf("forged coordinate accepted: player=%s x=%f y=%f", p.ID, p.X, p.Y)
			}
		}
	}
	if result.GameResult == nil {
		t.Fatal("GameResult is nil")
	}
	if result.GameResult.RoomID != result.RoomID {
		t.Fatalf("GameResult.RoomID = %q, want %q", result.GameResult.RoomID, result.RoomID)
	}
	if len(result.SavedResults) != 1 {
		t.Fatalf("saved results = %d, want 1", len(result.SavedResults))
	}
	if result.SavedResults[0].RequestID != result.GameResult.RequestID {
		t.Fatalf("saved RequestID = %q, want %q", result.SavedResults[0].RequestID, result.GameResult.RequestID)
	}
}

func TestRunE2ERequiresCC(t *testing.T) {
	if _, err := RunE2E(context.Background(), Options{Players: 4, CC: ""}); err == nil {
		t.Fatal("RunE2E() error = nil, want missing CC error")
	}
}

func TestRunE2ERequiresAtLeastTwoPlayers(t *testing.T) {
	if _, err := RunE2E(context.Background(), Options{Players: 1, CC: "unused"}); err == nil {
		t.Fatal("RunE2E() error = nil, want players error")
	}
}
