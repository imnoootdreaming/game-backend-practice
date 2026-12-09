# 阶段 1 消息时序图

本文描述 `cmd/bench` 四人端到端联调时，客户端、gateway、匹配器、房间与 SQLite 之间的消息顺序。客户端先通过 HTTP 登录拿到 token，再用 token 升级 WebSocket；后续业务帧统一使用“4 字节长度前缀 + JSON”的协议格式。

```mermaid
sequenceDiagram
    participant C as CLI Client
    participant G as gateway
    participant S as session.Manager
    participant L as lobby.Manager
    participant M as match.Matcher
    participant R as room.Room
    participant DB as SQLite Store

    C->>G: POST /login {player_id, nickname}
    G->>S: Login(player_id)
    S-->>G: Session{player_id, token, expires_at}
    G->>L: Login(player_id)
    G-->>C: LoginResp{code, player_id, token, expires_at}
    C->>G: GET /ws?token&player_id
    G->>S: Authenticate(token, player_id)
    S-->>G: valid session

    C->>G: ReadyReq{ready=true, rank}
    G->>M: Enqueue 4 players
    M-->>G: match.Result with 4 player IDs
    G-->>C: MatchStart{match_id, player_ids}
    G-->>C: RoomAssign{room_id, player_ids, tick_hz}

    C->>G: InputCmd{seq, move_x, move_y, fire, timestamp, x=999, y=999}
    Note over G,R: JSON 解码只保留协议字段；伪造的 x/y 被忽略
    G->>R: ApplyInput(player_id, cmd)
    loop 每 50ms（20Hz）
        R-->>C: Snapshot{room_id, tick, players}
    end

    R->>G: resultSink(GameResult)
    G->>DB: Save(request_id, room_id, winner_id, scores, ended_at)
    G-->>C: GameResult{room_id, request_id, winner_id, scores, ended_at}
    Note over C,DB: 联调脚本停止 gateway 后重新打开同一 SQLite 文件，按 room_id 查询战绩
    C->>DB: ListByRoom(room_id)
    DB-->>C: []GameResult
```

## 关键断言

- 4 个客户端拿到同一个 `roomID`。
- `Snapshot.Tick` 单调递增；权威坐标不会被客户端伪造的 `x/y` 改写。
- 对局结束后客户端收到 `GameResult`，同一 SQLite 文件能查到唯一一条战绩。
