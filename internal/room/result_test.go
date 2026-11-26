package room

import (
	"context"
	"sync"
	"testing"
	"time"

	"game-backend-practice/internal/protocol"
)

// TestRoomApplyInputFireCountsKill 验证击杀归属：把目标打到 0 血时，射手击杀数加一。
func TestRoomApplyInputFireCountsKill(t *testing.T) {
	r, err := NewRoom("room-1", []string{"p1", "p2"})
	if err != nil {
		t.Fatalf("NewRoom() error = %v", err)
	}
	base := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }
	r.Players["p2"].X = 1
	r.Players["p2"].HP = 25

	if err := r.ApplyInput("p1", protocol.InputCmd{Seq: 1, Fire: true}); err != nil {
		t.Fatalf("ApplyInput(fire) error = %v", err)
	}
	if got := r.Players["p1"].Kills; got != 1 {
		t.Fatalf("p1.Kills = %d, want 1", got)
	}
	if got := r.Players["p2"].HP; got != 0 {
		t.Fatalf("p2.HP = %d, want 0", got)
	}
}

// TestRoomFinished 验证结束判定的边界：至少两人且存活人数不超过一人。
func TestRoomFinished(t *testing.T) {
	tests := []struct {
		name     string          // 用例名
		players  []string        // 房间初始玩家
		alive    map[string]bool // 该玩家是否存活
		wantDone bool            // 期望是否已结束
	}{
		{"two alive", []string{"p1", "p2"}, map[string]bool{"p1": true, "p2": true}, false},
		{"one alive", []string{"p1", "p2"}, map[string]bool{"p1": true, "p2": false}, true},
		{"three one alive", []string{"p1", "p2", "p3"}, map[string]bool{"p1": false, "p2": false, "p3": true}, true},
		{"single player", []string{"p1"}, map[string]bool{"p1": true}, false},
		{"no players", nil, map[string]bool{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := NewRoom("room-1", tt.players)
			if err != nil && len(tt.players) > 0 {
				t.Fatalf("NewRoom() error = %v", err)
			}
			if err != nil {
				r = &Room{Players: make(map[string]*Player)}
			}
			for id, ok := range tt.alive {
				r.Players[id] = &Player{ID: id}
				if !ok {
					r.Players[id].HP = 0
				} else {
					r.Players[id].HP = initialHP
				}
			}
			if got := r.Finished(); got != tt.wantDone {
				t.Fatalf("Finished() = %v, want %v", got, tt.wantDone)
			}
		})
	}
}

// TestRoomBuildResult 验证战绩生成：胜者为存活且击杀最高者，积分表覆盖全部玩家。
func TestRoomBuildResult(t *testing.T) {
	r, err := NewRoom("room-1", []string{"p1", "p2", "p3"})
	if err != nil {
		t.Fatalf("NewRoom() error = %v", err)
	}
	endedAt := time.Date(2026, 11, 26, 12, 30, 0, 0, time.UTC)
	r.now = func() time.Time { return endedAt }
	r.Players["p2"].HP = 0
	r.Players["p3"].HP = 0
	r.Players["p1"].Kills = 2
	r.Players["p2"].Kills = 1

	got, err := r.BuildResult("req-1")
	if err != nil {
		t.Fatalf("BuildResult() error = %v", err)
	}
	if got.RoomID != "room-1" || got.RequestID != "req-1" {
		t.Fatalf("result identity = %+v, want room-1/req-1", got)
	}
	if got.WinnerID != "p1" {
		t.Fatalf("WinnerID = %q, want p1", got.WinnerID)
	}
	if got.EndedAt != endedAt.Unix() {
		t.Fatalf("EndedAt = %d, want %d", got.EndedAt, endedAt.Unix())
	}
	wantScores := map[string]int32{"p1": 2, "p2": 1, "p3": 0}
	if len(got.Scores) != len(wantScores) {
		t.Fatalf("scores = %+v, want %+v", got.Scores, wantScores)
	}
	for id, score := range wantScores {
		if got.Scores[id] != score {
			t.Fatalf("scores[%s] = %d, want %d", id, got.Scores[id], score)
		}
	}
}

// TestRoomBuildResultRejectsUnfinished 验证错误路径：对局未结束时不能生成战绩。
func TestRoomBuildResultRejectsUnfinished(t *testing.T) {
	r, err := NewRoom("room-1", []string{"p1", "p2"})
	if err != nil {
		t.Fatalf("NewRoom() error = %v", err)
	}
	if _, err := r.BuildResult("req-1"); err == nil {
		t.Fatal("BuildResult() error = nil, want unfinished error")
	}
}

// TestRoomBuildResultRejectsEmptyRequestID 验证错误路径：幂等键不能为空。
func TestRoomBuildResultRejectsEmptyRequestID(t *testing.T) {
	r, err := NewRoom("room-1", []string{"p1", "p2"})
	if err != nil {
		t.Fatalf("NewRoom() error = %v", err)
	}
	r.Players["p2"].HP = 0
	if _, err := r.BuildResult(""); err == nil {
		t.Fatal("BuildResult(empty requestID) error = nil, want error")
	}
}

// TestRoomBuildResultDrawHasEmptyWinner 验证边界：全员阵亡且击杀相同时没有胜者。
func TestRoomBuildResultDrawHasEmptyWinner(t *testing.T) {
	r, err := NewRoom("room-1", []string{"p1", "p2"})
	if err != nil {
		t.Fatalf("NewRoom() error = %v", err)
	}
	r.Players["p1"].HP = 0
	r.Players["p2"].HP = 0

	got, err := r.BuildResult("req-draw")
	if err != nil {
		t.Fatalf("BuildResult() error = %v", err)
	}
	if got.WinnerID != "" {
		t.Fatalf("WinnerID = %q, want empty on draw", got.WinnerID)
	}
}

// TestRoomRunEmitsResultOnceWhenFinished 验证 ticker 闭环：对局结束后只回调一次战绩。
func TestRoomRunEmitsResultOnceWhenFinished(t *testing.T) {
	r, err := NewRoom("room-1", []string{"p1", "p2"})
	if err != nil {
		t.Fatalf("NewRoom() error = %v", err)
	}
	r.Players["p2"].HP = 0

	var mu sync.Mutex
	calls := 0
	var got *protocol.GameResult
	r.SetResultSink(func(result *protocol.GameResult) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		got = result
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx, time.Millisecond) }()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		seen := calls
		mu.Unlock()
		if seen >= 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("result sink calls = %d, want 1", calls)
	}
	if got == nil || got.RequestID != "result-room-1" || got.RoomID != "room-1" {
		t.Fatalf("result = %+v, want room-1/result-room-1", got)
	}
}
