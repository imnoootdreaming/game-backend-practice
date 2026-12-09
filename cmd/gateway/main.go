// package main 表示这是一个可直接运行的程序入口，而不是被别人引用的库
package main

import (
	"context"       // 带超时地控制"优雅关闭"最多等多久
	"encoding/json" // HTTP 登录请求/响应的 JSON 编解码
	"errors"        // 判断错误是不是 http.ErrServerClosed（服务正常关闭）
	"flag"          // 解析命令行参数，例如 -config
	"log/slog"      // Go 1.21+ 内置的结构化日志库，日志会带 key=value 字段
	"net/http"      // HTTP 服务器与路由
	"os"            // 访问标准输出、退出程序
	"os/signal"     // 监听操作系统信号（Ctrl+C 等）
	"sort"          // 结算广播时按玩家 ID 排序，保证顺序稳定
	"syscall"       // 定义 SIGINT / SIGTERM 等信号常量
	"time"          // 由 tickHz 计算 ticker 间隔

	"github.com/gorilla/websocket" // WebSocket 消息类型常量（二进制业务帧）

	"game-backend-practice/internal/config"   // 本项目自己的配置加载包
	"game-backend-practice/internal/lobby"    // 1.5 的大厅服务（状态机 + 组队）
	"game-backend-practice/internal/match"    // 1.6 的匹配器与等待队列
	"game-backend-practice/internal/protocol" // 消息定义与编解码
	"game-backend-practice/internal/room"     // 1.7 的房间注册表
	"game-backend-practice/internal/session"  // 1.3 的 token 与会话表
	"game-backend-practice/internal/storage"  // 1.8 的战绩持久化
	"game-backend-practice/internal/ws"       // 1.4 的 WebSocket 接入层
)

// newHandler 创建 HTTP 请求路由器。
// 单独抽成函数，是为了让测试能直接调用它，而不用真的启动一个服务器。
func newHandler(wsServer *ws.Server, sessions *session.Manager, lobbyManager *lobby.Manager) http.Handler {
	mux := http.NewServeMux() // 创建 mux 路由表
	// 整体流程 :
	// 	CLI 先走 HTTP 登录拿到 token
	// 再用 token 连 /ws (player_id 留空时由服务端生成)
	// HandleFunc 向路由表中新增规则
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.LoginReq                                    // req : 用于接收客户端发送的 JSON
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil { // json.NewDecoder(r.Body) : 创建 JSON 解码器从请求体 r.Body 读取数据以填入 req
			http.Error(w, "invalid login request", http.StatusBadRequest)
			return
		}
		sess, err := sessions.Login(req.PlayerID) // 调用会话管理器登录
		if err != nil {
			slog.Error("http login failed", "err", err)
			http.Error(w, "login failed", http.StatusInternalServerError)
			return
		}
		if err := lobbyManager.Login(sess.PlayerID); err != nil { // 把刚登录的玩家登记进大厅状态机
			slog.Error("lobby login after HTTP login failed", "player", sess.PlayerID, "err", err)
			http.Error(w, "login failed", http.StatusInternalServerError)
			return
		}
		// 把登陆结果写回客户端
		w.Header().Set("Content-Type", "application/json") // 设置响应头 Content-Type: application/json
		_ = json.NewEncoder(w).Encode(protocol.LoginResp{  // 创建一个 JSON 编码器，直接把数据编码后写进 w
			Code:      0,
			PlayerID:  sess.PlayerID,
			Token:     sess.Token,
			ExpiresAt: sess.ExpiresAt.Unix(),
		})
	})
	// Go 1.22+ 支持 "GET /healthz" 这种带 HTTP 方法的路由写法：
	// 只有 GET 请求会命中，POST 等其他方法会自动返回 405（方法不允许）。
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// 返回一个最简单的健康检查响应：服务还活着
		_, _ = w.Write([]byte(`{"status":"ok"}`)) // 写响应体
	})
	mux.Handle("GET /ws", wsServer) // HTTP 协议升级为 WebSocket 协议
	return mux
}

// newMatcher 从 gateway 配置创建匹配器；队列与成局回调由调用方注入。
func newMatcher(cfg *config.Config, queue *match.Queue, onMatched func(match.Result) error) (*match.Matcher, error) {
	return match.NewMatcherWithConfig(queue, cfg.MatcherConfig(), onMatched)
}

// messageSender 是连接上发送业务帧的最小能力；ws.Conn 天然满足，测试 fake 也能满足。
type messageSender interface {
	Send(kind int, data []byte) error
}

// broadcastSnapshot 把一帧权威快照编码后发给快照中列出的在线玩家。
func broadcastSnapshot(registry *ws.Registry, snap *protocol.Snapshot) error {
	frame, err := protocol.Encode(snap)
	if err != nil {
		return err
	}
	for _, state := range snap.Players {
		// 只发给本房间玩家；重连恢复属于 2.1，这里先跳过掉线连接。
		peer, ok := registry.Get(state.ID)
		if !ok {
			continue
		}
		sender, ok := peer.(messageSender)
		if !ok {
			continue
		}
		if err := sender.Send(websocket.BinaryMessage, frame); err != nil {
			return err
		}
	}
	return nil
}

// resultPlayerIDs 返回战绩中按 ID 排序的玩家列表，保证广播与状态流转顺序稳定。
func resultPlayerIDs(result *protocol.GameResult) []string {
	ids := make([]string, 0, len(result.Scores))
	for id := range result.Scores {
		ids = append(ids, id)
	}
	// map 遍历顺序不稳定，排序后再广播，避免不同玩家看到不同顺序。
	sort.Strings(ids)
	return ids
}

// broadcastGameResult 把结算帧发给本局在线玩家；掉线玩家跳过，重连恢复属于 2.1。
func broadcastGameResult(registry *ws.Registry, result *protocol.GameResult) error {
	frame, err := protocol.Encode(result)
	if err != nil {
		return err
	}
	for _, playerID := range resultPlayerIDs(result) {
		peer, ok := registry.Get(playerID)
		if !ok {
			continue
		}
		sender, ok := peer.(messageSender)
		if !ok {
			continue
		}
		if err := sender.Send(websocket.BinaryMessage, frame); err != nil {
			return err
		}
	}
	return nil
}

// settleResult 保存战绩、广播结算消息，并把本局玩家从结算中带回大厅。
func settleResult(manager *lobby.Manager, registry *ws.Registry, store storage.Store, result *protocol.GameResult) {
	playerIDs := resultPlayerIDs(result)
	// 离线玩家可能不能推进状态，但不能阻断整局战绩落库与广播。
	for _, playerID := range playerIDs {
		if err := manager.Settle(playerID); err != nil {
			slog.Warn("settle state failed", "player", playerID, "err", err)
		}
	}
	if err := store.Save(context.Background(), *result); err != nil {
		slog.Error("save game result failed", "room", result.RoomID, "err", err)
		return
	}
	if err := broadcastGameResult(registry, result); err != nil {
		slog.Error("broadcast game result failed", "room", result.RoomID, "err", err)
	}
	for _, playerID := range playerIDs {
		if err := manager.FinishSettle(playerID); err != nil {
			slog.Warn("finish settle failed", "player", playerID, "err", err)
		}
	}
}

// onMatched 把一次匹配结果转换成房间创建、tick 启动、快照广播、状态流转与两条消息下发。
func onMatched(ctx context.Context, manager *lobby.Manager, registry *ws.Registry, rooms *room.Manager, store storage.Store, tickHz int) func(match.Result) error {
	return func(r match.Result) error {
		if tickHz <= 0 {
			return errors.New("room: tick hz must be positive")
		}
		roomID := "room-" + r.MatchID
		// 先建房间再通知玩家，避免客户端收到 RoomAssign 后找不到对应权威状态。
		created, err := rooms.Create(roomID, r.PlayerIDs)
		if err != nil {
			return err
		}
		// 每帧快照广播给房间玩家；广播失败只记日志，不让单个连接拖垮整个房间 tick。
		created.SetSnapshotSink(func(s *protocol.Snapshot) {
			if err := broadcastSnapshot(registry, s); err != nil {
				slog.Error("broadcast snapshot failed", "room", roomID, "err", err)
			}
		})
		// room 保证只回调一次结算，这里负责落库、广播与大厅状态收尾。
		created.SetResultSink(func(result *protocol.GameResult) {
			settleResult(manager, registry, store, result)
		})
		// 成局即启动权威时钟；ctx 取消时房间 ticker 随之停止。
		go func() {
			if err := created.Run(ctx, time.Second/time.Duration(tickHz)); err != nil {
				slog.Error("room ticker stopped", "room", roomID, "err", err)
			}
		}()
		startFrame, err := protocol.Encode(&protocol.MatchStart{MatchID: r.MatchID, PlayerIDs: r.PlayerIDs})
		if err != nil {
			return err
		}
		assignFrame, err := protocol.Encode(&protocol.RoomAssign{RoomID: roomID, PlayerIDs: r.PlayerIDs, TickHz: tickHz})
		if err != nil {
			return err
		}
		for _, playerID := range r.PlayerIDs {
			if err := manager.AssignRoom(playerID); err != nil {
				return err
			}
			peer, ok := registry.Get(playerID)
			if !ok {
				// 玩家已掉线：状态仍推进，重连恢复属于 2.1 的范围。
				continue
			}
			sender, ok := peer.(messageSender)
			if !ok {
				continue
			}
			if err := sender.Send(websocket.BinaryMessage, startFrame); err != nil {
				return err
			}
			if err := sender.Send(websocket.BinaryMessage, assignFrame); err != nil {
				return err
			}
		}
		return nil
	}
}

// main 是程序入口。启动流程依次为：
// 1. 解析命令行参数；2. 加载配置；3. 设置日志；4. 启动 HTTP 服务；5. 等退出信号并优雅关闭
func main() {
	// -config 允许指定配置文件路径，默认是 configs/config.yaml
	configPath := flag.String("config", "configs/config.yaml", "path to YAML config file")
	flag.Parse()

	// 配置读不出来（文件不存在 / 格式错 / 值非法）就直接报错退出，不带着错误启动
	cfg, err := config.Load(*configPath)
	if err != nil {
		slog.Error("load config failed", "path", *configPath, "err", err)
		os.Exit(1)
	}

	// 把配置里的 info/debug 等字符串转成 slog 能用的日志级别
	var levelVar slog.LevelVar
	if err := levelVar.UnmarshalText([]byte(cfg.Log.Level)); err != nil {
		slog.Error("invalid log level", "level", cfg.Log.Level, "err", err)
		os.Exit(1)
	}
	// 设置为全局默认 logger，后面所有 slog.Info/Error 都按这个级别输出
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: &levelVar})))

	// 1.8 战绩存储：先打开 SQLite 文件，成局回调才能在对局结束时落库。
	resultStore, err := storage.NewSQLiteStore(cfg.Storage.SQLitePath)
	if err != nil {
		slog.Error("create result store failed", "path", cfg.Storage.SQLitePath, "err", err)
		os.Exit(1)
	}
	defer func() {
		if err := resultStore.Close(); err != nil {
			slog.Error("close result store failed", "err", err)
		}
	}()

	// 会话管理器 : 玩家账号登录成功后拿到登录态票据。后续进大厅、重连、进房间都要证明“我是这个玩家”
	sessions, err := session.NewManager([]byte(cfg.Session.Secret), cfg.Session.TokenTTL)
	if err != nil {
		slog.Error("create session manager failed", "err", err)
		os.Exit(1)
	}

	// 1.5 大厅服务：玩家状态机 + 组队；房间处理器等 1.7 才接入，暂时用 nil 兜底
	lobbyManager, err := lobby.NewManager(cfg.Game.TeamSize)
	if err != nil {
		slog.Error("create lobby manager failed", "err", err)
		os.Exit(1)
	}

	// 1.6 匹配器：成局回调需要 ws 注册表、房间注册表和可取消上下文，所以先建好依赖再建匹配器。
	matchQueue := match.NewQueue()
	roomManager := room.NewManager()
	wsServer := ws.NewServer(sessions, ws.NewRouter(
		lobby.NewHandlerWithMatch(lobbyManager, matchQueue),
		room.NewHandler(roomManager),
	))
	// 派生一个可取消的上下文：调用 cancelMatch 就能通知匹配器与房间 ticker 停下
	matchCtx, cancelMatch := context.WithCancel(context.Background())
	// 兜底 defer : main 返回时执行上下文取消 => 内部会关闭一个叫 Done() 的通道，所有持有 matchCtx 并在 select 里监听 <-ctx.Done() 的地方都会立刻被唤醒
	defer cancelMatch()
	matcher, err := newMatcher(cfg, matchQueue, onMatched(matchCtx, lobbyManager, wsServer.Registry(), roomManager, resultStore, cfg.Game.TickHz))
	if err != nil {
		slog.Error("create matcher failed", "err", err)
		os.Exit(1)
	}
	// 匹配器放到后台协程跑，主协程继续往下启动 HTTP 服务
	go func() {
		// Run 会一直阻塞扫描，收到取消信号才退出；异常退出才记日志
		if err := matcher.Run(matchCtx, cfg.Match.ScanInterval); err != nil {
			slog.Error("matcher stopped", "err", err)
		}
	}()

	// 组装 HTTP 服务器
	// 监听地址、路由、请求头超时都来自配置文件 config.go
	srv := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           newHandler(wsServer, sessions, lobbyManager),
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout,
	}

	// 用 goroutine 启动服务器，主 goroutine 继续往下走，去等待退出信号
	go func() {
		slog.Info("gateway listening", "addr", cfg.Server.Addr)
		// 监听端口并启动 HTTP 服务
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			// ErrServerClosed 是我们主动关闭服务，不算错误；其他错误才记录
			slog.Error("server error", "err", err)
		}
	}()

	// 阻塞在这里，直到收到 Ctrl+C（SIGINT）或终止信号（SIGTERM）
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	// 收到 Ctrl+C（SIGINT）或终止信号（SIGTERM）
	// 	=> 内部会关闭一个叫 Done() 的通道，所有持有 matchCtx 并在 select 里监听 <-ctx.Done() 的地方都会立刻被唤醒
	cancelMatch()
	// 优雅关闭：给现有请求最多 shutdown_timeout 秒处理完，而不是直接掐断
	slog.Info("shutting down gateway", "timeout", cfg.Server.ShutdownTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		slog.Error("shutdown error", "err", err)
	}
	slog.Info("gateway stopped")
}
