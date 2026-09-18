package dingtalk

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/open-dingtalk/dingtalk-stream-sdk-go/chatbot"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/chatintake"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
)

// fakeStream 同时扮演钉钉的两个面：换连接端点的 HTTP 接口，和 Stream 的 websocket。
type fakeStream struct {
	opens atomic.Int32
	conns chan *websocket.Conn
	api   *httptest.Server
	ws    *httptest.Server
}

func newFakeStream(t *testing.T) *fakeStream {
	t.Helper()
	f := &fakeStream{conns: make(chan *websocket.Conn, 8)}
	upgrader := websocket.Upgrader{}
	f.ws = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		f.conns <- conn
	}))
	f.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/gateway/connections/open" {
			http.NotFound(w, r)
			return
		}
		f.opens.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"endpoint": "ws" + strings.TrimPrefix(f.ws.URL, "http"),
			"ticket":   "ticket",
		})
	}))
	t.Cleanup(func() { f.api.Close(); f.ws.Close() })
	return f
}

func (f *fakeStream) nextConn(t *testing.T) *websocket.Conn {
	t.Helper()
	select {
	case conn := <-f.conns:
		t.Cleanup(func() { conn.Close() })
		return conn
	case <-time.After(3 * time.Second):
		t.Fatal("client never connected")
		return nil
	}
}

type recordingTexts struct {
	mu    sync.Mutex
	texts []string
}

func (r *recordingTexts) Handle(_ context.Context, _ domain.ChatAddress, text, _ string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.texts = append(r.texts, text)
	return "收到：" + text
}

func (r *recordingTexts) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.texts...)
}

func startStream(t *testing.T, f *fakeStream, texts TextHandler, replier Replier) (context.CancelFunc, chan struct{}) {
	t.Helper()
	return startStreamWithBackoff(t, f, texts, replier, 10*time.Millisecond)
}

func startStreamWithBackoff(t *testing.T, f *fakeStream, texts TextHandler, replier Replier, backoff time.Duration) (context.CancelFunc, chan struct{}) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := NewHandler("tenant-1", chatintake.Service{}, texts, nil, replier, logger)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx, "app-key", "app-secret", handler, logger, streamConfig{
			openAPIHost: f.api.URL,
			backoff:     func(int) time.Duration { return backoff },
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return cancel, done
}

// 这是停用后旧连接复活那个缺陷的回归测试：停下来之后，既不能还连着，也不能
// 再去开新连接。
func TestStreamStopsForGoodWhenItsContextEnds(t *testing.T) {
	f := newFakeStream(t)
	cancel, done := startStream(t, f, &recordingTexts{}, &fakeReplier{})
	conn := f.nextConn(t)

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("run did not return after its context ended")
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("server side should see the connection closed, got %v", err)
	}
	// 退避只有 10ms；等它的几十倍，确认没有任何东西再去连。
	time.Sleep(300 * time.Millisecond)
	if got := f.opens.Load(); got != 1 {
		t.Fatalf("connection endpoint opened %d times, want exactly 1", got)
	}
	select {
	case <-f.conns:
		t.Fatal("a stopped stream reconnected")
	default:
	}
}

func TestStreamReconnectsAfterTheServerDropsIt(t *testing.T) {
	f := newFakeStream(t)
	startStream(t, f, &recordingTexts{}, &fakeReplier{})
	first := f.nextConn(t)
	first.Close()
	f.nextConn(t)
	if got := f.opens.Load(); got < 2 {
		t.Fatalf("connection endpoint opened %d times, want a fresh endpoint for the reconnect", got)
	}
}

func TestStreamReconnectsWhenTheServerAsksToDisconnect(t *testing.T) {
	f := newFakeStream(t)
	startStream(t, f, &recordingTexts{}, &fakeReplier{})
	first := f.nextConn(t)
	if err := first.WriteJSON(map[string]any{
		"specVersion": "1.0", "type": "SYSTEM",
		"headers": map[string]string{"topic": "disconnect", "messageId": "d-1", "contentType": "application/json"},
		"data":    "{}",
	}); err != nil {
		t.Fatal(err)
	}
	f.nextConn(t)
}

func TestStreamDispatchesBotMessagesAndAcksThem(t *testing.T) {
	f := newFakeStream(t)
	texts := &recordingTexts{}
	replier := &fakeReplier{}
	startStream(t, f, texts, replier)
	conn := f.nextConn(t)

	botMessage, _ := json.Marshal(chatbot.BotCallbackDataModel{
		MsgId: "m-1", Msgtype: "text", SenderStaffId: "staff-1", ConversationType: "1",
		SessionWebhook: "https://hook.example/s1", Text: chatbot.BotCallbackDataTextModel{Content: "菜单"},
	})
	if err := conn.WriteJSON(map[string]any{
		"specVersion": "1.0", "type": "CALLBACK",
		"headers": map[string]string{"topic": "/v1.0/im/bot/messages/get", "messageId": "frame-1", "contentType": "application/json"},
		"data":    string(botMessage),
	}); err != nil {
		t.Fatal(err)
	}
	var ack struct {
		Code    int               `json:"code"`
		Headers map[string]string `json:"headers"`
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if err := conn.ReadJSON(&ack); err != nil {
		t.Fatalf("no ack for the bot message: %v", err)
	}
	if ack.Code != 200 || ack.Headers["messageId"] != "frame-1" {
		t.Fatalf("ack = %+v, want code 200 for frame-1", ack)
	}
	if got := texts.seen(); len(got) != 1 || got[0] != "菜单" {
		t.Fatalf("text handler saw %v", got)
	}
	if got := replier.last(); got != "收到：菜单" {
		t.Fatalf("reply = %q", got)
	}

	// 服务端的 ping 要回 pong，数据原样带回。
	if err := conn.WriteJSON(map[string]any{
		"specVersion": "1.0", "type": "SYSTEM",
		"headers": map[string]string{"topic": "ping", "messageId": "p-1", "contentType": "application/json"},
		"data":    `{"opaque":"abc"}`,
	}); err != nil {
		t.Fatal(err)
	}
	var pong struct {
		Code    int               `json:"code"`
		Headers map[string]string `json:"headers"`
		Data    string            `json:"data"`
	}
	if err := conn.ReadJSON(&pong); err != nil {
		t.Fatalf("no pong: %v", err)
	}
	if pong.Code != 200 || pong.Headers["messageId"] != "p-1" || pong.Data != `{"opaque":"abc"}` {
		t.Fatalf("pong = %+v", pong)
	}
}

func TestGroupChatMessagesGetOnlyTheRedirectReply(t *testing.T) {
	texts := &recordingTexts{}
	replier := &fakeReplier{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := NewHandler("tenant-1", chatintake.Service{}, texts, nil, replier, logger)
	for _, conversationType := range []string{"2", ""} {
		_, _ = handler.Handle(context.Background(), &chatbot.BotCallbackDataModel{
			MsgId: "g-1", Msgtype: "text", SenderStaffId: "staff-1", ConversationType: conversationType,
			SessionWebhook: "https://hook.example/g", Text: chatbot.BotCallbackDataTextModel{Content: "漏票"},
		})
		if got := replier.last(); got != replyGroupChat {
			t.Fatalf("conversation type %q replied %q", conversationType, got)
		}
	}
	if got := texts.seen(); len(got) != 0 {
		t.Fatalf("group messages reached the dialogue: %v", got)
	}
}

// 服务端主动要求换连接（轮换、发布）不是失败，要立即重连，不能先等退避——否则
// 每次轮换都会有一段时间收不到任何消息。
func TestServerRequestedDisconnectReconnectsWithoutBackoff(t *testing.T) {
	f := newFakeStream(t)
	startStreamWithBackoff(t, f, &recordingTexts{}, &fakeReplier{}, time.Minute)
	first := f.nextConn(t)
	if err := first.WriteJSON(map[string]any{
		"specVersion": "1.0", "type": "SYSTEM",
		"headers": map[string]string{"topic": "disconnect", "messageId": "d-1", "contentType": "application/json"},
		"data":    "{}",
	}); err != nil {
		t.Fatal(err)
	}
	// 退避设成一分钟；三秒内连回来就说明没走退避。
	f.nextConn(t)
}
