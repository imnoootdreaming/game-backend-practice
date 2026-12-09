package main

import (
	"strings"
	"testing"

	"game-backend-practice/internal/protocol"
)

func TestFormatSummary(t *testing.T) {
	result := Result{
		RoomID:    "room-1",
		Snapshots: []protocol.Snapshot{{Tick: 1}, {Tick: 2}},
		GameResult: &protocol.GameResult{
			WinnerID: "p1",
		},
		SavedResults: []protocol.GameResult{{RequestID: "req-1"}},
	}
	got := formatSummary(result)
	for _, want := range []string{"room=room-1", "snapshots=2", "winner=p1", "saved=1"} {
		if !strings.Contains(got, want) {
			t.Fatalf("formatSummary() = %q, want containing %q", got, want)
		}
	}
}

func TestFormatSummaryWithoutGameResult(t *testing.T) {
	got := formatSummary(Result{RoomID: "room-1"})
	if !strings.Contains(got, "winner=<none>") {
		t.Fatalf("formatSummary() = %q, want winner placeholder", got)
	}
}
