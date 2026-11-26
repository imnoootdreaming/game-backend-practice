package room

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"game-backend-practice/internal/protocol"
	"game-backend-practice/internal/sim"
)

const (
	initialHP       int32         = 100                    // 玩家进入房间时的初始血量
	maxMovePerInput float32       = 1                      // 单条输入允许的最大位移，防止客户端一帧瞬移
	fireCooldown    time.Duration = 200 * time.Millisecond // 同一玩家两次开火的最小间隔
	hitRange        float32       = 2                      // 开火命中判定的最大距离，按服务器坐标计算
	hitDamage       int32         = 25                     // 单次命中造成的血量伤害
	resultIDPrefix  string        = "result-"              // 房间自动结算时生成 requestID 的前缀
)

// Player 是房间内一名玩家的权威状态，客户端不能直接改写这些字段。
type Player struct {
	ID         string    // 玩家 ID
	X          float32   // 服务器计算出的 X 坐标
	Y          float32   // 服务器计算出的 Y 坐标
	HP         int32     // 当前血量
	Kills      int32     // 该玩家造成的击杀数，用于结算积分
	LastSeq    uint64    // 服务端已应用的最后一条输入序列号
	LastFireAt time.Time // 服务器记录的上次开火时间，用于射速冷却
}

// Room 是一局对战的权威状态容器，Tick 单调递增。
type Room struct {
	mu           sync.RWMutex               // 保护 Players、Tick、两个 Sink 与 settled 的并发读写
	ID           string                     // 房间 ID
	Players      map[string]*Player         // 房间内玩家，按玩家 ID 索引
	Tick         uint64                     // 当前逻辑帧号
	now          func() time.Time           // 服务器时钟，测试可替换为固定时间
	snapshotSink func(*protocol.Snapshot)   // 每个 tick 生成快照后的回调，nil 表示不广播
	resultSink   func(*protocol.GameResult) // 对局结束时触发的结算回调，nil 表示不处理
	settled      bool                       // 是否已触发过结算，防止后续 tick 重复回调
}

// NewRoom 创建房间并为每位玩家初始化权威状态。
func NewRoom(id string, playerIDs []string) (*Room, error) {
	if id == "" {
		return nil, errors.New("room: id must not be empty")
	}
	if len(playerIDs) == 0 {
		return nil, errors.New("room: at least one player required")
	}
	r := &Room{
		ID:      id,
		Players: make(map[string]*Player, len(playerIDs)),
		now:     time.Now,
	}
	// 用 seen 去重，避免同一个玩家在权威状态里被初始化两次。
	seen := make(map[string]struct{}, len(playerIDs))
	for _, playerID := range playerIDs {
		if playerID == "" {
			return nil, errors.New("room: player id must not be empty")
		}
		if _, ok := seen[playerID]; ok {
			return nil, fmt.Errorf("room: duplicate player %q", playerID)
		}
		seen[playerID] = struct{}{}
		r.Players[playerID] = &Player{ID: playerID, HP: initialHP}
	}
	return r, nil
}

// AddPlayer 加入一名新玩家；空 ID 或已在房间内都拒绝。
func (r *Room) AddPlayer(playerID string) error {
	if playerID == "" {
		return errors.New("room: player id must not be empty")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.Players[playerID]; ok {
		return fmt.Errorf("room: player %q already in room", playerID)
	}
	r.Players[playerID] = &Player{ID: playerID, HP: initialHP}
	return nil
}

// RemovePlayer 移除玩家；不存在的玩家视为错误，方便上层发现状态不一致。
func (r *Room) RemovePlayer(playerID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.Players[playerID]; !ok {
		return fmt.Errorf("room: player %q not in room", playerID)
	}
	delete(r.Players, playerID)
	return nil
}

// Advance 推进一个逻辑帧。
func (r *Room) Advance() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Tick++
}

// CurrentTick 返回当前逻辑帧号；读锁避免与 ticker 写入竞争。
func (r *Room) CurrentTick() uint64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.Tick
}

// ApplyInput 用服务器权威状态应用一条输入。
// playerID 来自已鉴权连接，cmd.PlayerID 不可信，因此这里直接忽略消息体里的身份字段。
func (r *Room) ApplyInput(playerID string, cmd protocol.InputCmd) error {
	if playerID == "" {
		return errors.New("room: player id must not be empty")
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.Players[playerID]
	if !ok {
		return fmt.Errorf("room: player %q not in room", playerID)
	}
	// 旧 seq 和重复 seq 直接忽略，避免客户端重放导致重复移动。
	if cmd.Seq <= p.LastSeq {
		return nil
	}
	// 先校验位移幅度再写状态，拒绝一帧内瞬移的输入。
	if !sim.MoveAllowed(cmd.MoveX, cmd.MoveY, maxMovePerInput) {
		return fmt.Errorf("room: input move out of range: x=%f y=%f", cmd.MoveX, cmd.MoveY)
	}
	// 开火冷却不通过时整条输入都不生效，避免客户端靠高频点击绕过射速。
	if cmd.Fire && !p.LastFireAt.IsZero() && now.Sub(p.LastFireAt) < fireCooldown {
		return fmt.Errorf("room: fire cooldown active for %q", playerID)
	}
	p.X += cmd.MoveX
	p.Y += cmd.MoveY
	if cmd.Fire {
		p.LastFireAt = now
		r.applyHit(playerID, p)
	}
	p.LastSeq = cmd.Seq
	return nil
}

// applyHit 在已持锁前提下按服务器坐标结算命中，跳过射手和已阵亡目标。
func (r *Room) applyHit(shooterID string, shooter *Player) {
	for targetID, target := range r.Players {
		// 射手不会打到自己，已阵亡目标也不重复扣血。
		if targetID == shooterID || target.HP <= 0 {
			continue
		}
		if sim.InRange(shooter.X, shooter.Y, target.X, target.Y, hitRange) {
			beforeHP := target.HP
			target.HP = sim.ApplyDamage(target.HP, hitDamage)
			// 只在血量从正数跌到 0 的那一刻记一次击杀，避免对尸体重复开火刷分。
			if beforeHP > 0 && target.HP == 0 {
				shooter.Kills++
			}
		}
	}
}

// playerIDsLocked 在调用方已持锁时返回按 ID 排序的玩家列表。
func (r *Room) playerIDsLocked() []string {
	ids := make([]string, 0, len(r.Players))
	for id := range r.Players {
		ids = append(ids, id)
	}
	// 排序后再填列表，避免 map 遍历顺序造成同帧内容不一致。
	sort.Strings(ids)
	return ids
}

// Finished 判断对局是否可以结算：至少两人参与，且最多一人存活。
func (r *Room) Finished() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.finishedLocked()
}

// finishedLocked 在调用方已持锁时判断结束条件，供 Finished 与一次性结算复用。
func (r *Room) finishedLocked() bool {
	if len(r.Players) < 2 {
		return false
	}
	alive := 0
	// 统计存活人数；单人房间不自动结束，避免练习局刚建成就结算。
	for _, p := range r.Players {
		if p.HP > 0 {
			alive++
		}
	}
	return alive <= 1
}

// BuildResult 在当前权威状态上生成战绩；未结束或缺少幂等键时拒绝。
func (r *Room) BuildResult(requestID string) (*protocol.GameResult, error) {
	if strings.TrimSpace(requestID) == "" {
		return nil, errors.New("room: request id must not be empty")
	}
	if !r.Finished() {
		return nil, errors.New("room: game is not finished")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	ids := r.playerIDsLocked()
	scores := make(map[string]int32, len(ids))
	winnerID := ""
	winnerKills := int32(0)
	hasWinner := false
	// 按 ID 升序选出存活且击杀最高者；击杀相同时保留 ID 最小者，保证结果稳定。
	for _, id := range ids {
		p := r.Players[id]
		scores[id] = p.Kills
		if p.HP > 0 && (!hasWinner || p.Kills > winnerKills) {
			winnerID = id
			winnerKills = p.Kills
			hasWinner = true
		}
	}
	return &protocol.GameResult{
		RoomID:    r.ID,
		RequestID: requestID,
		WinnerID:  winnerID,
		Scores:    scores,
		EndedAt:   r.now().Unix(),
	}, nil
}

// Snapshot 生成当前权威状态的快照；玩家按 ID 排序，保证同一 tick 的广播顺序稳定。
func (r *Room) Snapshot() *protocol.Snapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ids := r.playerIDsLocked()
	players := make([]protocol.PlayerState, 0, len(ids))
	for _, id := range ids {
		p := r.Players[id]
		players = append(players, protocol.PlayerState{
			ID:      id,
			X:       p.X,
			Y:       p.Y,
			HP:      p.HP,
			LastSeq: p.LastSeq,
		})
	}
	return &protocol.Snapshot{RoomID: r.ID, Tick: r.Tick, Players: players}
}

// SetSnapshotSink 设置每个 tick 生成快照后的回调；传 nil 可关闭广播。
func (r *Room) SetSnapshotSink(fn func(*protocol.Snapshot)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.snapshotSink = fn
}

// SetResultSink 设置对局结束时触发的结算回调；传 nil 可关闭结算通知。
func (r *Room) SetResultSink(fn func(*protocol.GameResult)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resultSink = fn
}

// maybeSettle 在对局首次结束时生成战绩并回调；settled 保证后续 tick 不再重复结算。
func (r *Room) maybeSettle() {
	r.mu.Lock()
	if r.settled || !r.finishedLocked() {
		r.mu.Unlock()
		return
	}
	r.settled = true
	sink := r.resultSink
	r.mu.Unlock()
	if sink == nil {
		return
	}
	result, err := r.BuildResult(resultIDPrefix + r.ID)
	if err != nil {
		return
	}
	sink(result)
}

// Run 按 interval 周期推进逻辑帧，直到 ctx 取消。
func (r *Room) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		return errors.New("room: tick interval must be positive")
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	// 同一个 select 同时等待 tick 与取消信号，保证房间销毁时能立刻退出。
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			r.Advance()
			// 回调在锁外执行，避免广播阻塞时反过来卡住房间状态读写。
			r.mu.RLock()
			sink := r.snapshotSink
			r.mu.RUnlock()
			if sink != nil {
				sink(r.Snapshot())
			}
			// 快照发完后再检查结算，保证客户端先看到终局状态，再收到战绩。
			r.maybeSettle()
		}
	}
}
