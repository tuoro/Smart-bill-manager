package dingtalk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/open-dingtalk/dingtalk-stream-sdk-go/chatbot"
	"github.com/open-dingtalk/dingtalk-stream-sdk-go/client"
	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
	"github.com/open-dingtalk/dingtalk-stream-sdk-go/utils"
)

// 连接的生命周期由这里全权负责，不交给 SDK。
//
// SDK 的自动重连用 context.Background() 无限循环：主动 Close 也会触发它，而且
// 一旦启动就取消不掉。停用、删除或换凭据之后，旧连接会带着旧的处理器复活——
// 照样收单、回「已收到」，钉钉还会把消息分给这条僵尸连接。凭据在钉钉侧失效时，
// 它每 3 秒重试一次，永不停止。
//
// 所以这里只借用 SDK 的两样东西：换取连接端点（鉴权与订阅登记）和帧的编解码。
// 拨号、保活、断线重连、关闭都绑在调用方给的 ctx 上：ctx 结束即连接结束，
// 不会有任何东西在它之后重新连上。
const (
	// 这么久没有读到任何东西（消息、服务端 ping 或我们 ping 的 pong）就判定连接已死。
	readIdle = 90 * time.Second
	// 主动 ping 的间隔，必须明显短于 readIdle。
	pingEvery = 30 * time.Second
	// 连上后撑过这么久才把退避重置回起点，避免「连上立刻断」时退避失效。
	stableAfter = time.Minute

	firstBackoff = 5 * time.Second
	maxBackoff   = 5 * time.Minute
)

var errServerRequestedDisconnect = errors.New("server requested disconnect")

// streamConfig 让测试能把开放平台地址指向本地假服务器。生产环境留空。
type streamConfig struct {
	openAPIHost string
	backoff     func(attempt int) time.Duration
}

// Run 维持一条到钉钉的出站长连接（Stream 模式），直到 ctx 结束。
// 不需要公网入站：系统主动连出去，与 IMAP 轮询同一个形状。
//
// 连不上或断线都按退避重试，而不是让整个服务进程因为钉钉连不上而退出：
// 收单通道断了不该拖垮记账本身。
func Run(ctx context.Context, appKey, appSecret string, handler *Handler, logger *slog.Logger) {
	run(ctx, appKey, appSecret, handler, logger, streamConfig{})
}

func run(ctx context.Context, appKey, appSecret string, handler *Handler, logger *slog.Logger, config streamConfig) {
	attempt := 0
	for {
		started := time.Now()
		err := session(ctx, appKey, appSecret, handler, logger, config)
		if ctx.Err() != nil {
			logger.Info("dingtalk stream stopped")
			return
		}
		if time.Since(started) >= stableAfter {
			attempt = 0
		}
		// 服务端主动要求换连接（轮换、发布）不是失败：立即重连，不计入退避。
		wait := time.Duration(0)
		if !errors.Is(err, errServerRequestedDisconnect) {
			wait = backoffFor(attempt, config)
			attempt++
		}
		logger.Warn("dingtalk stream disconnected", "error", err, "retry_in", wait)
		select {
		case <-ctx.Done():
			logger.Info("dingtalk stream stopped")
			return
		case <-time.After(wait):
		}
	}
}

func backoffFor(attempt int, config streamConfig) time.Duration {
	if config.backoff != nil {
		return config.backoff(attempt)
	}
	wait := firstBackoff
	for i := 0; i < attempt && wait < maxBackoff; i++ {
		wait *= 2
	}
	if wait > maxBackoff {
		wait = maxBackoff
	}
	return wait
}

// session 建一条连接并读到它结束。返回时连接一定已经关闭。
func session(ctx context.Context, appKey, appSecret string, handler *Handler, logger *slog.Logger, config streamConfig) error {
	options := []client.ClientOption{
		client.WithAppCredential(client.NewAppCredentialConfig(appKey, appSecret)),
		// 关掉 SDK 的重连：我们从不调用它的 Start，它的处理循环也就不会跑，但留着
		// 这个开关以免哪天有人改回去时悄悄复活那条取消不掉的重连路径。
		client.WithAutoReconnect(false),
	}
	if config.openAPIHost != "" {
		options = append(options, client.WithOpenApiHost(config.openAPIHost))
	}
	cli := client.NewStreamClient(options...)
	cli.RegisterChatBotCallbackRouter(chatbot.IChatBotMessageHandler(handler.Handle))

	endpoint, err := cli.GetConnectionEndpoint(ctx)
	if err != nil {
		return fmt.Errorf("open connection endpoint: %w", err)
	}
	conn, response, err := websocket.DefaultDialer.DialContext(ctx, fmt.Sprintf("%s?ticket=%s", endpoint.Endpoint, endpoint.Ticket), nil)
	if response != nil && response.Body != nil {
		response.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("dial stream: %w", err)
	}
	logger.Info("dingtalk stream connected")

	// ctx 结束时关掉连接，阻塞中的 ReadMessage 随即返回。
	stopWatching := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopWatching()
	defer conn.Close()

	// gorilla/websocket 同时只允许一个写者；ack 由多个处理协程并发写回。
	var writeMu sync.Mutex
	write := func(value any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteJSON(value)
	}

	extend := func() { _ = conn.SetReadDeadline(time.Now().Add(readIdle)) }
	extend()
	conn.SetPongHandler(func(string) error { extend(); return nil })

	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		ticker := time.NewTicker(pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-pingDone:
				return
			case <-ticker.C:
				// WriteControl 可与其他写并发调用。写失败不必在这里处理：
				// 连接真断了，读端很快会因超时或错误返回。
				_ = conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second))
			}
		}
	}()

	for {
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("read stream: %w", err)
		}
		extend()
		if messageType != websocket.TextMessage {
			continue
		}
		frame, err := payload.DecodeDataFrame(data)
		if err != nil || frame == nil || frame.Headers == nil {
			logger.Warn("dingtalk stream frame undecodable", "bytes", len(data))
			continue
		}
		// 服务端要换连接时会先发 disconnect。收到就立刻重连，而不是等它掐断。
		if frame.Type == utils.SubscriptionTypeKSystem && frame.GetTopic() == "disconnect" {
			return errServerRequestedDisconnect
		}
		// 处理可能要下载文件、写库，不能堵住读循环；ack 在处理完之后写回。
		go dispatch(ctx, cli, frame, write, logger)
	}
}

// dispatch 与 SDK 的 processDataFrame 同一套 ack 规则：没注册的主题回 404，
// 处理器返回错误回错误帧，其余回成功；消息 ID 与内容类型缺省时补上。
func dispatch(ctx context.Context, cli *client.StreamClient, frame *payload.DataFrame, write func(any) error, logger *slog.Logger) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logger.Error("dingtalk frame handler panicked", "topic", frame.GetTopic(), "panic", recovered)
		}
	}()
	var ack *payload.DataFrameResponse
	frameHandler, err := cli.GetHandler(frame.Type, frame.GetTopic())
	if err != nil || frameHandler == nil {
		ack = payload.NewDataFrameResponse(payload.DataFrameResponseStatusCodeKHandlerNotFound)
	} else {
		ack, err = frameHandler(ctx, frame)
		if err != nil && ack == nil {
			ack = payload.NewErrorDataFrameResponse(err)
		}
	}
	if ack == nil {
		ack = payload.NewSuccessDataFrameResponse()
	}
	if ack.GetHeader(payload.DataFrameHeaderKMessageId) == "" {
		ack.SetHeader(payload.DataFrameHeaderKMessageId, frame.GetMessageId())
	}
	if ack.GetHeader(payload.DataFrameHeaderKContentType) == "" {
		ack.SetHeader(payload.DataFrameHeaderKContentType, payload.DataFrameContentTypeKJson)
	}
	if ctx.Err() != nil {
		return
	}
	if err := write(ack); err != nil {
		logger.Warn("dingtalk ack failed", "topic", frame.GetTopic(), "error", err)
	}
}
