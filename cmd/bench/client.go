// Package bench 提供阶段 1 的轻量 CLI 验证客户端与端到端联调脚本。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"game-backend-practice/internal/protocol"
)

const (
	loginPath = "/login" // HTTP 登录入口，返回 playerID 与 token
	wsPath    = "/ws"    // WebSocket 业务入口，靠 token 鉴权
	inboxSize = 128      // 客户端消息缓冲，避免短暂拥塞阻塞服务端读取
)

// Client 是一个轻量测试客户端：先 HTTP 登录拿 token，再用 WebSocket 收发协议帧。
type Client struct {
	PlayerID  string                // 服务端确认的玩家 ID
	Token     string                // HTTP 登录签发的 token
	conn      *websocket.Conn       // 底层 WebSocket 连接
	inbox     chan protocol.Message // 已解码的业务消息队列
	done      chan struct{}         // 关闭信号
	writeMu   sync.Mutex            // 保护 conn 的并发写
	closeOnce sync.Once             // 保证 Close 只真正执行一次
	errMu     sync.Mutex            // 保护 readErr
	readErr   error                 // 读循环遇到的错误
}

// Login 通过 HTTP 登录并把同一身份接入 WebSocket。
func Login(ctx context.Context, httpBase, playerID, nickname string) (*Client, error) {
	base, err := normalizeHTTPBase(httpBase)
	if err != nil {
		return nil, err
	}
	reqBody, err := json.Marshal(protocol.LoginReq{PlayerID: playerID, Nickname: nickname})
	if err != nil {
		return nil, fmt.Errorf("bench: marshal login request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+loginPath, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("bench: create login request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	httpClient := &http.Client{Timeout: 5 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("bench: HTTP login: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bench: HTTP login status %d", resp.StatusCode)
	}
	var login protocol.LoginResp
	if err := json.NewDecoder(resp.Body).Decode(&login); err != nil {
		return nil, fmt.Errorf("bench: decode login response: %w", err)
	}
	if login.Code != 0 || login.PlayerID == "" || login.Token == "" {
		return nil, fmt.Errorf("bench: invalid login response %+v", login)
	}

	wsBase := httpBaseToWS(base)
	wsURL := wsBase + wsPath + "?token=" + url.QueryEscape(login.Token) + "&player_id=" + url.QueryEscape(login.PlayerID)
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("bench: dial websocket: %w", err)
	}
	c := &Client{
		PlayerID: login.PlayerID,
		Token:    login.Token,
		conn:     conn,
		inbox:    make(chan protocol.Message, inboxSize),
		done:     make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// normalizeHTTPBase 校验 HTTP 地址并去掉结尾斜杠，便于拼接路径。
func normalizeHTTPBase(base string) (string, error) {
	u, err := url.ParseRequestURI(base)
	if err != nil {
		return "", fmt.Errorf("bench: invalid base URL %q: %w", base, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("bench: base URL scheme must be http/https, got %q", u.Scheme)
	}
	return strings.TrimRight(base, "/"), nil
}

// httpBaseToWS 把 HTTP 基地址换成 WebSocket 基地址。
func httpBaseToWS(base string) string {
	trimmed := strings.TrimRight(base, "/")
	if strings.HasPrefix(trimmed, "https://") {
		return "wss://" + strings.TrimPrefix(trimmed, "https://")
	}
	if strings.HasPrefix(trimmed, "http://") {
		return "ws://" + strings.TrimPrefix(trimmed, "http://")
	}
	return trimmed
}

// Send 编码并写出一条业务消息；连接关闭后拒绝写入。
func (c *Client) Send(msg protocol.Message) error {
	frame, err := protocol.Encode(msg)
	if err != nil {
		return fmt.Errorf("bench: encode message: %w", err)
	}
	return c.SendRaw(frame)
}

// SendRaw 写出一帧已编码的协议帧，便于构造带非法字段的端到端测试输入。
func (c *Client) SendRaw(frame []byte) error {
	select {
	case <-c.done:
		return errors.New("bench: client closed")
	default:
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	select {
	case <-c.done:
		return errors.New("bench: client closed")
	default:
	}
	if err := c.conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
		return fmt.Errorf("bench: write message: %w", err)
	}
	return nil
}

// Messages 返回已解码业务消息 channel，交给上层压力测试或断言逻辑消费。
func (c *Client) Messages() <-chan protocol.Message { return c.inbox }

// Close 幂等关闭连接并唤醒读循环。
func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.done)
		err = c.conn.Close()
	})
	return err
}

// setReadErr 保存读循环错误，方便后续扩展诊断。
func (c *Client) setReadErr(err error) {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	c.readErr = err
}

// readLoop 连续读取 WebSocket 数据帧，并把一条消息里的多个协议帧逐个解码入队。
func (c *Client) readLoop() {
	defer c.Close()
	for {
		kind, data, err := c.conn.ReadMessage()
		if err != nil {
			c.setReadErr(err)
			return
		}
		if kind != websocket.TextMessage && kind != websocket.BinaryMessage {
			continue
		}
		dec := protocol.NewDecoder(bytes.NewReader(data))
		for {
			msg, err := dec.ReadMessage()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				c.setReadErr(err)
				return
			}
			select {
			case c.inbox <- msg:
			case <-c.done:
				return
			}
		}
	}
}
