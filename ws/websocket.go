package ws

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/fasthttp/websocket"
	"github.com/goccy/go-json"
	"github.com/valyala/fasthttp"
)

const (
	maxConcurrentMessages = 100
	maxPendingMessages    = 100
)

// Handler 创建 WebSocket JSON-RPC 处理器。连接断开时取消请求上下文；
// 待处理消息过多时尝试使用 1013 状态码关闭连接。
func Handler(rpc *JSONRPC2, upgrader *websocket.FastHTTPUpgrader) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		// The hijack callback runs after the request handler has returned.
		userAgent := string(ctx.UserAgent())
		err := upgrader.Upgrade(ctx, func(ws *websocket.Conn) {
			startTime := time.Now()
			remoteAddr := ws.RemoteAddr().String()
			defer func() {
				slog.Info("WebSocket session ended",
					"event", "session_end",
					"remote_addr", remoteAddr,
					"total_duration", time.Since(startTime).String(),
					"disconnected_at", time.Now().Format(time.RFC3339),
				)
			}()

			slog.Info("WebSocket session started",
				"event", "session_start",
				"remote_addr", remoteAddr,
				"user_agent", userAgent,
				"connected_at", startTime.Format(time.RFC3339),
			)

			inflight := make(chan struct{}, maxConcurrentMessages)
			admitted := make(chan struct{}, maxConcurrentMessages+maxPendingMessages)
			sessionCtx, cancel := context.WithCancel(context.Background())
			done := sessionCtx.Done()
			var stopOnce sync.Once
			stop := func() {
				stopOnce.Do(func() {
					cancel()
					// fasthttp's hijacked connection may implement Close as a
					// no-op until this callback returns. Close the underlying
					// connection so blocked reads and writes are interrupted.
					conn := ws.NetConn()
					if wrapped, ok := conn.(interface{ UnsafeConn() net.Conn }); ok {
						conn = wrapped.UnsafeConn()
					}
					_ = conn.Close()
				})
			}
			defer stop()
			// 用于串行写入响应
			responseChan := make(chan []byte, 100)

			writerDone := make(chan struct{})
			go func() {
				defer close(writerDone)
				for {
					select {
					case response := <-responseChan:
						err := ws.WriteMessage(websocket.TextMessage, response)
						slog.Debug("WebSocket message sent",
							"message", json.RawMessage(response),
							"remote_addr", remoteAddr,
							"message_type", "text",
						)
						if err != nil {
							slog.Error("WebSocket write error",
								"error", err,
								"remote_addr", remoteAddr,
							)
							stop()
							return
						}
					case <-done:
						slog.Info("WebSocket write loop stopped",
							"remote_addr", remoteAddr,
							"reason", "done_signal_received",
						)
						return
					}
				}
			}()

			// 主循环读取消息
		readLoop:
			for {
				_, message, err := ws.ReadMessage()
				if err != nil {
					if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
						slog.Error("WebSocket read error",
							"error", err,
							"remote_addr", remoteAddr,
							"operation", "read_message",
						)
					}
					break
				}

				slog.Debug("WebSocket message received",
					"message", json.RawMessage(message),
					"remote_addr", remoteAddr,
				)

				// Keep reading control frames while limiting both active and
				// waiting requests. Close an overloaded connection rather than
				// block the reader and lose disconnect notifications.
				select {
				case <-done:
					break readLoop
				case admitted <- struct{}{}:
				default:
					slog.Warn("WebSocket request queue full", "remote_addr", remoteAddr)
					_ = ws.WriteControl(websocket.CloseMessage,
						websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "too many pending requests"),
						time.Now().Add(time.Second))
					break readLoop
				}

				go func(msg []byte) {
					defer func() { <-admitted }()
					select {
					case inflight <- struct{}{}:
					case <-done:
						return
					}
					defer func() { <-inflight }()

					if sessionCtx.Err() != nil {
						return
					}
					response, err := rpc.HandleMessageContext(sessionCtx, msg)
					if sessionCtx.Err() != nil {
						return
					}
					if err != nil {
						slog.Error("RPC handle error",
							"error", err,
							"message", json.RawMessage(msg),
							"remote_addr", remoteAddr,
							"operation", "handle_message",
						)
						if errorResponse, err := rpc.createErrorResponse(nil, -32603, "Internal error", err.Error()); err == nil {
							select {
							case responseChan <- errorResponse:
							case <-done:
								// 连接已关闭，丢弃响应
								slog.Warn("RPC error response discarded",
									"reason", "connection_closed",
									"remote_addr", remoteAddr,
									"error", err,
								)
							}
						}
						return
					}

					// 如果是通知，不需要响应
					if response == nil {
						return
					}

					// 发送响应到写入器
					select {
					case responseChan <- response:
					case <-done:
						// 连接已关闭，丢弃响应
					}
				}(message)
			}

			// 关闭连接，通知所有 goroutine
			stop()
			// Request methods may ignore cancellation; they do not retain ws.
			<-writerDone
		})

		if err != nil {
			var handshakeError websocket.HandshakeError
			if errors.As(err, &handshakeError) {
				slog.Error("WebSocket handshake error", "error", err)
			}
		}
	}
}
