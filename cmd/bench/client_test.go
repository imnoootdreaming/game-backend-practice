package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"game-backend-practice/internal/protocol"
	"game-backend-practice/internal/session"
	"game-backend-practice/internal/ws"
)

// recordingBenchHandler 记录 bench 客户端发来的消息类型，便于断言真实连接可用。
type recordingBenchHandler struct {
	mu    sync.Mutex // 保护 types 的并发读写
	types []string   // 已收到的消息类型
}

func (h *recordingBenchHandler) Handle(_ context.Context, _ *ws.Conn, msg protocol.Message) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.types = append(h.types, msg.Type())
	return nil
}

// Types 返回已收到消息类型的副本。
func (h *recordingBenchHandler) Types() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.types...)
}

// newBenchTestServer 搭一个只用于客户端测试的 HTTP+WS 服务。
func newBenchTestServer(t *testing.T) (string, *ws.Server, *recordingBenchHandler) {
	t.Helper()
	mgr, err := session.NewManager([]byte("bench-test-secret"), time.Hour)
	if err != nil {
		t.Fatalf("session.NewManager() error = %v", err)
	}
	rec := &recordingBenchHandler{}
	wsServer := ws.NewServer(mgr, ws.NewRouter(rec, rec))
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		var req protocol.LoginReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		sess, err := mgr.Login(req.PlayerID)
		if err != nil {
			http.Error(w, "login failed", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(protocol.LoginResp{
			PlayerID:  sess.PlayerID,
			Token:     sess.Token,
			ExpiresAt: sess.ExpiresAt.Unix(),
		})
	})
	mux.Handle("GET /ws", wsServer)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts.URL, wsServer, rec
}

// waitForBench 在限时内等待条件成立，避免测试永久卡住。
func waitForBench(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met within 2s")
}

func TestClientLoginConnectsAndSends(t *testing.T) {
	baseURL, wsServer, rec := newBenchTestServer(t)
	client, err := Login(context.Background(), baseURL, "", "bot-1")
	if err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	defer client.Close()
	if client.PlayerID == "" || client.Token == "" {
		t.Fatalf("client identity = %+v, want playerID and token", client)
	}
	waitForBench(t, func() bool { return wsServer.Registry().Len() == 1 })

	if err := client.Send(&protocol.ReadyReq{PlayerID: client.PlayerID, Ready: true, Rank: 1000}); err != nil {
		t.Fatalf("Send(ReadyReq) error = %v", err)
	}
	waitForBench(t, func() bool { return len(rec.Types()) == 1 })
	if got := rec.Types()[0]; got != protocol.TypeReadyReq {
		t.Fatalf("server got %q, want ReadyReq", got)
	}
}

func TestClientReceivesDecodedMessages(t *testing.T) {
	baseURL, wsServer, _ := newBenchTestServer(t)
	client, err := Login(context.Background(), baseURL, "p1", "bot-1")
	if err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	defer client.Close()
	waitForBench(t, func() bool { return wsServer.Registry().Len() == 1 })

	peer, ok := wsServer.Registry().Get("p1")
	if !ok {
		t.Fatal("p1 not registered")
	}
	frame, err := protocol.Encode(&protocol.MatchStart{MatchID: "match-1", PlayerIDs: []string{"p1"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.(*ws.Conn).Send(websocket.BinaryMessage, frame); err != nil {
		t.Fatalf("send MatchStart: %v", err)
	}

	select {
	case msg := <-client.Messages():
		start, ok := msg.(*protocol.MatchStart)
		if !ok || start.MatchID != "match-1" {
			t.Fatalf("received %+v, want MatchStart match-1", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client did not receive server message")
	}
}

func TestClientLoginRejectsHTTPError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied", http.StatusForbidden)
	}))
	defer ts.Close()

	if _, err := Login(context.Background(), ts.URL, "", "bot-1"); err == nil {
		t.Fatal("Login() error = nil, want HTTP error")
	}
}

func TestClientLoginRejectsMalformedBaseURL(t *testing.T) {
	if _, err := Login(context.Background(), "://bad-url", "", "bot-1"); err == nil {
		t.Fatal("Login() error = nil, want URL error")
	}
}

func TestClientSendAfterCloseFails(t *testing.T) {
	baseURL, wsServer, _ := newBenchTestServer(t)
	client, err := Login(context.Background(), baseURL, "", "bot-1")
	if err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	waitForBench(t, func() bool { return wsServer.Registry().Len() == 1 })
	if err := client.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := client.Send(&protocol.ReadyReq{Ready: true}); err == nil {
		t.Fatal("Send() after Close error = nil, want error")
	}
}

func TestConvertHTTPBaseToWS(t *testing.T) {
	got := httpBaseToWS("http://127.0.0.1:8080")
	if got != "ws://127.0.0.1:8080" {
		t.Fatalf("httpBaseToWS() = %q, want ws://127.0.0.1:8080", got)
	}
	if !strings.HasPrefix(got, "ws://") {
		t.Fatalf("converted URL missing ws scheme: %q", got)
	}
}

func TestClientSendRawFrame(t *testing.T) {
	baseURL, wsServer, rec := newBenchTestServer(t)
	client, err := Login(context.Background(), baseURL, "", "bot-1")
	if err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	defer client.Close()
	waitForBench(t, func() bool { return wsServer.Registry().Len() == 1 })

	frame, err := protocol.Encode(&protocol.ReadyReq{Ready: true, Rank: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SendRaw(frame); err != nil {
		t.Fatalf("SendRaw() error = %v", err)
	}
	waitForBench(t, func() bool { return len(rec.Types()) == 1 })
	if got := rec.Types()[0]; got != protocol.TypeReadyReq {
		t.Fatalf("server got %q, want ReadyReq", got)
	}
}
