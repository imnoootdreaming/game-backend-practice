// Package storage 提供对局战绩的持久化能力；阶段 1 用本地 SQLite 文件，接口预留 MySQL 替换空间。
package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"game-backend-practice/internal/protocol" // 直接复用协议层定义的 GameResult，避免重复结构

	_ "github.com/mattn/go-sqlite3" // 注册 database/sql 的 CGO SQLite 驱动；本机已配置 llvm-mingw gcc
)

const driverName = "sqlite3" // database/sql 使用的 SQLite 驱动名

// createTableSQL 创建战绩表；request_id 作主键，保证重复结算请求不会落两条记录。
const createTableSQL = `CREATE TABLE IF NOT EXISTS game_results (
	request_id TEXT PRIMARY KEY,
	room_id TEXT NOT NULL,
	winner_id TEXT NOT NULL,
	scores_json TEXT NOT NULL,
	ended_at INTEGER NOT NULL
)`

// createRoomIndexSQL 为按房间查询战绩建立索引，避免数据变多后全表扫描。
const createRoomIndexSQL = `CREATE INDEX IF NOT EXISTS idx_game_results_room ON game_results(room_id, ended_at)`

// insertSQL 用 INSERT OR IGNORE 实现幂等：同一 requestID 再写时直接跳过。
const insertSQL = `INSERT OR IGNORE INTO game_results (request_id, room_id, winner_id, scores_json, ended_at) VALUES (?, ?, ?, ?, ?)`

// selectByRequestSQL 按幂等键读取单条战绩。
const selectByRequestSQL = `SELECT request_id, room_id, winner_id, scores_json, ended_at FROM game_results WHERE request_id = ?`

// selectByRoomSQL 按房间读取战绩，并按结束时间排序，保证查询结果稳定。
const selectByRoomSQL = `SELECT request_id, room_id, winner_id, scores_json, ended_at FROM game_results WHERE room_id = ? ORDER BY ended_at ASC, request_id ASC`

// ErrNotFound 表示按 requestID 没有找到战绩。
var ErrNotFound = errors.New("storage: result not found")

// Store 抽象战绩的写入与查询，SQLite 是当前实现，后续可替换为 MySQL 或远程存储。
type Store interface {
	Save(ctx context.Context, result protocol.GameResult) error                   // 保存一条战绩
	Get(ctx context.Context, requestID string) (protocol.GameResult, error)       // 按 requestID 查询单条战绩
	ListByRoom(ctx context.Context, roomID string) ([]protocol.GameResult, error) // 按房间查询战绩列表
	Close() error                                                                 // 释放底层连接
}

// SQLiteStore 用 SQLite 文件保存对局战绩，适用于阶段 1 单机部署。
type SQLiteStore struct {
	db *sql.DB // 底层数据库连接池；由 Close 统一释放
}

// NewSQLiteStore 打开（必要时创建）SQLite 文件并初始化表结构。
func NewSQLiteStore(path string) (*SQLiteStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("storage: sqlite path must not be empty")
	}
	if dir := filepath.Dir(path); dir != "." {
		// SQLite 不会自动建父目录，先补目录再打开，避免首次启动直接失败。
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create sqlite dir %q: %w", dir, err)
		}
	}
	// 使用 file: URI，避免 Windows 路径中的盘符冒号被误判为 DSN 参数。
	db, err := sql.Open(driverName, "file:"+filepath.ToSlash(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	// SQLite 单文件写场景下限制一个连接，避免并发写时出现 database is locked。
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(createTableSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create result table: %w", err)
	}
	if _, err := db.Exec(createRoomIndexSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create result index: %w", err)
	}
	return &SQLiteStore{db: db}, nil
}

// Save 保存一条战绩；空战绩被拒，重复 requestID 静默跳过。
func (s *SQLiteStore) Save(ctx context.Context, result protocol.GameResult) error {
	if err := validateResult(result); err != nil {
		return err
	}
	scores, err := json.Marshal(result.Scores)
	if err != nil {
		return fmt.Errorf("marshal scores: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, insertSQL, result.RequestID, result.RoomID, result.WinnerID, string(scores), result.EndedAt); err != nil {
		return fmt.Errorf("insert result %q: %w", result.RequestID, err)
	}
	return nil
}

// rowScanner 抽象 *sql.Row 与 *sql.Rows 的 Scan 能力，避免单条和列表查询重复解码。
type rowScanner interface {
	Scan(dest ...any) error
}

// scanResult 从一行数据库记录还原成协议层战绩。
func scanResult(scanner rowScanner) (protocol.GameResult, error) {
	var requestID string  // 结算幂等键
	var roomID string     // 房间 ID
	var winnerID string   // 获胜玩家 ID
	var scoresJSON string // 序列化后的积分表
	var endedAt int64     // 结束时间（Unix 秒）
	if err := scanner.Scan(&requestID, &roomID, &winnerID, &scoresJSON, &endedAt); err != nil {
		return protocol.GameResult{}, err
	}
	scores := make(map[string]int32)
	if err := json.Unmarshal([]byte(scoresJSON), &scores); err != nil {
		return protocol.GameResult{}, fmt.Errorf("unmarshal scores: %w", err)
	}
	return protocol.GameResult{
		RoomID:    roomID,
		RequestID: requestID,
		WinnerID:  winnerID,
		Scores:    scores,
		EndedAt:   endedAt,
	}, nil
}

// Get 按 requestID 查询单条战绩；未找到时返回 ErrNotFound。
func (s *SQLiteStore) Get(ctx context.Context, requestID string) (protocol.GameResult, error) {
	result, err := scanResult(s.db.QueryRowContext(ctx, selectByRequestSQL, requestID))
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.GameResult{}, ErrNotFound
	}
	if err != nil {
		return protocol.GameResult{}, fmt.Errorf("get result %q: %w", requestID, err)
	}
	return result, nil
}

// ListByRoom 按房间查询全部战绩。
func (s *SQLiteStore) ListByRoom(ctx context.Context, roomID string) ([]protocol.GameResult, error) {
	rows, err := s.db.QueryContext(ctx, selectByRoomSQL, roomID)
	if err != nil {
		return nil, fmt.Errorf("list results for room %q: %w", roomID, err)
	}
	defer rows.Close()

	results := make([]protocol.GameResult, 0)
	// 逐行读取查询结果；scanResult 负责把 JSON 积分列还原为 map。
	for rows.Next() {
		result, err := scanResult(rows)
		if err != nil {
			return nil, fmt.Errorf("scan result for room %q: %w", roomID, err)
		}
		results = append(results, result)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate results for room %q: %w", roomID, err)
	}
	return results, nil
}

// Close 关闭数据库连接池。
func (s *SQLiteStore) Close() error { return s.db.Close() }

// validateResult 拒绝空战绩，避免把脏数据写进库。
func validateResult(result protocol.GameResult) error {
	if strings.TrimSpace(result.RoomID) == "" {
		return errors.New("storage: room id must not be empty")
	}
	if strings.TrimSpace(result.RequestID) == "" {
		return errors.New("storage: request id must not be empty")
	}
	if len(result.Scores) == 0 {
		return errors.New("storage: scores must not be empty")
	}
	return nil
}
