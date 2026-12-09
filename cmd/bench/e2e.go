package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"game-backend-practice/internal/protocol"
	"game-backend-practice/internal/storage"
)

const (
	defaultPlayers   = 4                      // 阶段 1 验收要求的默认客户端数量
	healthTimeout    = 10 * time.Second       // 等待 gateway 健康检查通过的最长时间
	messageTimeout   = 15 * time.Second       // 等待单条关键消息的最长时间
	fireCooldownWait = 210 * time.Millisecond // 两次开火之间等待，略大于服务端 200ms 冷却
	shotsToKill      = 4                      // 每个目标 100HP、单发 25HP，四发即可淘汰
	forgedCoordinate = 999                    // 客户端伪造的坐标值，服务器必须忽略
	stopTimeout      = 3 * time.Second        // 停止 gateway 子进程时的最长等待
)

// Options 是端到端联调的可调参数。
type Options struct {
	Players int    // 参与联调的客户端数量，<=0 时使用 defaultPlayers
	CC      string // CGO gcc 可执行文件，供 go-sqlite3 编译使用
}

// Result 是端到端联调收集到的关键证据。
type Result struct {
	RoomID       string                // 所有客户端进入的同一房间 ID
	Snapshots    []protocol.Snapshot   // 收集到的权威快照，按接收顺序保存
	GameResult   *protocol.GameResult  // 客户端收到的结算消息
	SavedResults []protocol.GameResult // 从 SQLite 查询到的战绩
}

// RunE2E 启动 gateway、驱动 N 个客户端完成一局，并验证快照、权威坐标与战绩落库。
func RunE2E(ctx context.Context, opts Options) (Result, error) {
	players := opts.Players
	if players <= 0 {
		players = defaultPlayers
	}
	if players < 2 {
		return Result{}, errors.New("bench: e2e requires at least 2 players")
	}
	if strings.TrimSpace(opts.CC) == "" {
		return Result{}, errors.New("bench: CC must be set to a gcc executable for CGO SQLite")
	}

	root, err := findRepoRoot()
	if err != nil {
		return Result{}, err
	}
	tmpDir, err := os.MkdirTemp("", "bench-e2e-")
	if err != nil {
		return Result{}, fmt.Errorf("bench: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	addr, err := freeAddr()
	if err != nil {
		return Result{}, err
	}
	sqlitePath := filepath.Join(tmpDir, "results.db")
	configPath := filepath.Join(tmpDir, "config.yaml")
	if err := writeE2EConfig(configPath, addr, sqlitePath); err != nil {
		return Result{}, err
	}

	gatewayCtx, stopGateway := context.WithCancel(ctx)
	cmd := exec.CommandContext(gatewayCtx, goBinary(), "run", "./cmd/gateway", "-config", configPath)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=1", "CC="+opts.CC)
	// 诊断直跑与单测差异时可用 BENCH_E2E_VERBOSE=1 打开子进程日志。
	if os.Getenv("BENCH_E2E_VERBOSE") != "" {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	}
	waitCh := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		stopGateway()
		return Result{}, fmt.Errorf("bench: start gateway: %w", err)
	}
	go func() { waitCh <- cmd.Wait() }()
	defer func() {
		stopGateway()
		select {
		case <-waitCh:
		case <-time.After(stopTimeout):
			_ = cmd.Process.Kill()
			<-waitCh
		}
	}()

	baseURL := "http://" + addr
	if err := waitHealthy(baseURL); err != nil {
		return Result{}, err
	}

	clients := make([]*Client, 0, players)
	defer func() {
		for _, c := range clients {
			_ = c.Close()
		}
	}()
	for i := 0; i < players; i++ {
		c, err := Login(ctx, baseURL, "", fmt.Sprintf("bot-%d", i))
		if err != nil {
			return Result{}, fmt.Errorf("bench: login client %d: %w", i, err)
		}
		clients = append(clients, c)
		if err := c.Send(&protocol.ReadyReq{Ready: true, Rank: 1000}); err != nil {
			return Result{}, fmt.Errorf("bench: ready client %d: %w", i, err)
		}
	}

	roomID, err := waitSameRoom(ctx, clients)
	if err != nil {
		return Result{}, err
	}

	resultCh, snapshotCh := startCollectors(ctx, clients)
	if err := sendForgedInput(clients[0], 1); err != nil {
		return Result{}, err
	}
	for seq := uint64(2); seq < uint64(2+shotsToKill); seq++ {
		if err := clients[0].Send(&protocol.InputCmd{Seq: seq, Fire: true, Timestamp: time.Now().UnixMilli()}); err != nil {
			return Result{}, fmt.Errorf("bench: fire seq=%d: %w", seq, err)
		}
		// 最后一发之后不用再等冷却，结算消息由服务端 tick 主动推送。
		if seq < uint64(2+shotsToKill-1) {
			time.Sleep(fireCooldownWait)
		}
	}

	gameResult, err := collectGameResults(ctx, resultCh, players)
	if err != nil {
		return Result{}, err
	}
	saved, err := loadSavedResults(sqlitePath, roomID)
	if err != nil {
		return Result{}, err
	}

	result := Result{
		RoomID:       roomID,
		Snapshots:    drainSnapshots(snapshotCh),
		GameResult:   gameResult,
		SavedResults: saved,
	}
	return result, nil
}

// findRepoRoot 向上查找包含 go.mod 的目录，作为 go run 的工作目录。
func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("bench: get working dir: %w", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", errors.New("bench: go.mod not found from working dir")
}

// freeAddr 先占一个临时端口再释放，降低固定端口冲突概率。
func freeAddr() (string, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("bench: pick free port: %w", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		return "", fmt.Errorf("bench: release free port: %w", err)
	}
	return addr, nil
}

// writeE2EConfig 生成临时配置：小队人数 4、快速匹配、独立 SQLite 文件。
func writeE2EConfig(path, addr, sqlitePath string) error {
	content := fmt.Sprintf(`server:
  addr: %q
  read_header_timeout: 5s
  shutdown_timeout: 5s
log:
  level: "warn"
game:
  tick_hz: 20
  team_size: 4
match:
  scan_interval: 100ms
  base_rank_tolerance: 100
  rank_widen_step: 100
  rank_widen_interval: 30s
  room_sizes: [4]
session:
  secret: "e2e-secret"
  token_ttl: 30m
storage:
  driver: "sqlite"
  sqlite_path: %q
`, addr, filepath.ToSlash(sqlitePath))
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return fmt.Errorf("bench: write e2e config: %w", err)
	}
	return nil
}

// goBinary 优先使用当前 GOROOT 下的 go.exe，避免 shell PATH 未配置 go。
func goBinary() string {
	if root := runtime.GOROOT(); root != "" {
		candidate := filepath.Join(root, "bin", "go")
		if runtime.GOOS == "windows" {
			candidate += ".exe"
		}
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return "go"
}

// waitHealthy 轮询 /healthz，确认 gateway 已真正开始服务。
func waitHealthy(baseURL string) error {
	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(healthTimeout)
	for time.Now().Before(deadline) {
		resp, err := client.Get(baseURL + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("bench: gateway health check timeout at %s", baseURL)
}

// waitSameRoom 等待每个客户端收到 MatchStart 与 RoomAssign，并确认房间 ID 一致。
func waitSameRoom(ctx context.Context, clients []*Client) (string, error) {
	roomID := ""
	for i, c := range clients {
		if _, err := waitForType(ctx, c, protocol.TypeMatchStart); err != nil {
			return "", fmt.Errorf("bench: client %d MatchStart: %w", i, err)
		}
		id, err := waitRoomAssign(ctx, c)
		if err != nil {
			return "", fmt.Errorf("bench: client %d RoomAssign: %w", i, err)
		}
		// 第一个客户端确定基准房间，后续客户端必须与它完全一致。
		if roomID == "" {
			roomID = id
		} else if id != roomID {
			return "", fmt.Errorf("bench: client %d room %q, want %q", i, id, roomID)
		}
	}
	return roomID, nil
}

// waitForType 在超时前等待指定类型的消息，返回首个匹配消息。
func waitForType(ctx context.Context, c *Client, msgType string) (protocol.Message, error) {
	deadline := time.NewTimer(messageTimeout)
	defer deadline.Stop()
	for {
		select {
		case msg := <-c.Messages():
			if msg != nil && msg.Type() == msgType {
				return msg, nil
			}
		case <-deadline.C:
			return nil, fmt.Errorf("bench: timeout waiting %s", msgType)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// waitRoomAssign 专门等待 RoomAssign 并取出房间 ID。
func waitRoomAssign(ctx context.Context, c *Client) (string, error) {
	msg, err := waitForType(ctx, c, protocol.TypeRoomAssign)
	if err != nil {
		return "", err
	}
	assign, ok := msg.(*protocol.RoomAssign)
	if !ok {
		return "", fmt.Errorf("bench: unexpected RoomAssign type %T", msg)
	}
	return assign.RoomID, nil
}

// startCollectors 为每个客户端启动消息收集协程，汇总快照与结算消息。
func startCollectors(ctx context.Context, clients []*Client) (chan *protocol.GameResult, chan protocol.Snapshot) {
	results := make(chan *protocol.GameResult, len(clients))
	snapshots := make(chan protocol.Snapshot, 1024)
	for i, c := range clients {
		// 只取第一个客户端的快照做 tick 断言；多人快照会天然重复同一个 tick。
		collectSnapshots := i == 0
		go func(c *Client, collectSnapshots bool) {
			for {
				select {
				case msg := <-c.Messages():
					switch m := msg.(type) {
					case *protocol.Snapshot:
						if !collectSnapshots {
							continue
						}
						select {
						case snapshots <- *m:
						default:
						}
					case *protocol.GameResult:
						results <- m
						return
					}
				case <-ctx.Done():
					return
				}
			}
		}(c, collectSnapshots)
	}
	return results, snapshots
}

// sendForgedInput 发送带 x/y 伪造字段的 InputCmd 原始帧，验证服务端只认输入不认坐标。
func sendForgedInput(c *Client, seq uint64) error {
	payload := map[string]any{
		"player_id": c.PlayerID,
		"seq":       seq,
		"move_x":    0,
		"move_y":    0,
		"fire":      false,
		"timestamp": time.Now().UnixMilli(),
		"x":         forgedCoordinate,
		"y":         forgedCoordinate,
	}
	body, err := json.Marshal(protocol.Envelope{Type: protocol.TypeInputCmd, Payload: json.RawMessage(mustJSON(payload))})
	if err != nil {
		return fmt.Errorf("bench: marshal forged frame: %w", err)
	}
	frame := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(body)))
	copy(frame[4:], body)
	if err := c.SendRaw(frame); err != nil {
		return fmt.Errorf("bench: send forged frame: %w", err)
	}
	return nil
}

// mustJSON 把测试 payload 编码为 JSON；失败时 panic，因为这属于不可恢复的测试构造错误。
func mustJSON(v any) []byte {
	body, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return body
}

// collectGameResults 等待所有客户端都收到结算消息，并确认 requestID 一致。
func collectGameResults(ctx context.Context, results <-chan *protocol.GameResult, players int) (*protocol.GameResult, error) {
	var first *protocol.GameResult
	for i := 0; i < players; i++ {
		select {
		case result := <-results:
			if first == nil {
				first = result
				continue
			}
			if result.RequestID != first.RequestID {
				return nil, fmt.Errorf("bench: result requestID mismatch: %q vs %q", result.RequestID, first.RequestID)
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(messageTimeout):
			return nil, errors.New("bench: timeout waiting GameResult")
		}
	}
	return first, nil
}

// drainSnapshots 非阻塞地取走已收集的快照，避免测试结束后仍等待新帧。
func drainSnapshots(ch <-chan protocol.Snapshot) []protocol.Snapshot {
	snapshots := make([]protocol.Snapshot, 0)
	for {
		select {
		case snap := <-ch:
			snapshots = append(snapshots, snap)
		default:
			return snapshots
		}
	}
}

// loadSavedResults 在 gateway 停止后打开同一 SQLite 文件，按房间查询落库战绩。
func loadSavedResults(sqlitePath, roomID string) ([]protocol.GameResult, error) {
	store, err := storage.NewSQLiteStore(sqlitePath)
	if err != nil {
		return nil, fmt.Errorf("bench: open result store: %w", err)
	}
	defer store.Close()
	results, err := store.ListByRoom(context.Background(), roomID)
	if err != nil {
		return nil, fmt.Errorf("bench: query saved results: %w", err)
	}
	return results, nil
}
