// package main 是阶段 1 的端到端联调客户端入口。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
)

func main() {
	players := flag.Int("players", defaultPlayers, "number of clients in the e2e run")
	cc := flag.String("cc", os.Getenv("CC"), "gcc executable for CGO SQLite")
	flag.Parse()

	result, err := RunE2E(context.Background(), Options{Players: *players, CC: *cc})
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e failed:", err)
		os.Exit(1)
	}
	fmt.Println(formatSummary(result))
}

// formatSummary 把端到端结果压成一行，便于 Makefile 与 CI 日志阅读。
func formatSummary(result Result) string {
	winner := "<none>"
	if result.GameResult != nil {
		winner = result.GameResult.WinnerID
		if winner == "" {
			winner = "<draw>"
		}
	}
	return fmt.Sprintf("e2e ok: room=%s snapshots=%d winner=%s saved=%d",
		result.RoomID, len(result.Snapshots), winner, len(result.SavedResults))
}
