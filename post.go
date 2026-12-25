package eventx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"sync"
	"time"
)

const (
	postAssignAttempts = 3 // 单次事件最多尝试次数（含首次）
	postAssignTimeout  = 30 * time.Second
	postAssignBackoff  = 500 * time.Millisecond
)

// PostAssignURL 接收 post.assign 事件通知的地址
// 可在程序启动前直接修改，也可通过环境变量 EVENTX_POST_ASSIGN_URL 覆盖
var PostAssignURL = "http://127.0.0.1:8090/api/v1/auto_assign/conversation"

var (
	postAssignOnce   sync.Once
	postAssignClient = &http.Client{}
)

func init() {
	if url := os.Getenv("EVENTX_POST_ASSIGN_URL"); url != "" {
		PostAssignURL = url
	}
}

func PostAssignEvent() {
	// 保证监听器只注册一次，避免重复调用 InitPostEvent/PostAssignEvent 导致重复发送请求
	postAssignOnce.Do(func() {
		GlobalEmitter.On("post.assign", func(data any) {
			// 安全的类型断言
			eventData, ok := data.(map[string]any)
			if !ok {
				slog.Error("Invalid event data type", "data", data)
				return
			}

			// 安全的字段提取
			merchantID, ok := asInt64(eventData["merchant_id"])
			if !ok {
				slog.Error("Invalid merchant_id type", "merchant_id", eventData["merchant_id"])
				return
			}

			conversationID, ok := asInt64(eventData["conversation_id"])
			if !ok {
				slog.Error("Invalid conversation_id type", "conversation_id", eventData["conversation_id"])
				return
			}

			conTypeRaw, ok := asInt64(eventData["con_type"])
			if !ok || conTypeRaw < math.MinInt8 || conTypeRaw > math.MaxInt8 {
				slog.Error("Invalid con_type type", "con_type", eventData["con_type"])
				return
			}
			conType := int8(conTypeRaw)

			customerID, ok := asInt64(eventData["customer_id"])
			if !ok {
				slog.Error("Invalid customer_id type", "customer_id", eventData["customer_id"])
				return
			}

			// 构建POST请求数据
			postData := map[string]any{
				"merchant_id":     merchantID,
				"conversation_id": conversationID,
				"con_type":        conType,
				"customer_id":     customerID,
			}

			// 序列化请求体
			reqBody, err := json.Marshal(postData)
			if err != nil {
				slog.Error("Error marshalling request body", "error", err, "data", postData)
				return
			}

			if err := sendPostAssign(reqBody); err != nil {
				slog.Error("发送请求失败",
					"merchant_id", merchantID,
					"conversation_id", conversationID,
					"con_type", conType,
					"customer_id", customerID,
					"error", err)
				return
			}

			// 处理成功响应
			slog.Info("发送请求成功",
				"merchant_id", merchantID,
				"conversation_id", conversationID,
				"con_type", conType,
				"customer_id", customerID)
		})
	})
}

// sendPostAssign 发送分配请求，对网络错误和临时性服务端错误进行有限次重试
func sendPostAssign(reqBody []byte) error {
	var lastErr error
	backoff := postAssignBackoff

	for attempt := 1; attempt <= postAssignAttempts; attempt++ {
		retryable, err := doPostAssign(reqBody)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retryable || attempt == postAssignAttempts {
			break
		}
		slog.Warn("post.assign 请求失败，准备重试",
			"attempt", attempt,
			"max_attempts", postAssignAttempts,
			"backoff", backoff,
			"error", err)
		time.Sleep(backoff)
		backoff *= 2
	}
	return lastErr
}

// doPostAssign 执行单次请求，返回是否可重试以及错误信息
func doPostAssign(reqBody []byte) (retryable bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), postAssignTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, PostAssignURL, bytes.NewBuffer(reqBody))
	if err != nil {
		return false, fmt.Errorf("创建请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := postAssignClient.Do(req)
	if err != nil {
		// 网络错误、超时等临时故障可重试
		return true, fmt.Errorf("发送请求失败: %w", err)
	}
	defer resp.Body.Close()

	// 读取部分响应体用于日志，并丢弃剩余内容以便复用连接
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode == http.StatusOK {
		return false, nil
	}

	err = fmt.Errorf("服务端返回错误状态: %s, error_body: %s", resp.Status, string(body))
	// 5xx 与 429 视为临时故障可重试，其余 4xx 直接失败
	return resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests, err
}

// asInt64 将常见整数类型统一转换为 int64，兼容上游传递不同整数类型
func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int8:
		return int64(n), true
	case int16:
		return int64(n), true
	case int32:
		return int64(n), true
	case int64:
		return n, true
	case uint:
		if uint64(n) > math.MaxInt64 {
			return 0, false
		}
		return int64(n), true
	case uint8:
		return int64(n), true
	case uint16:
		return int64(n), true
	case uint32:
		return int64(n), true
	case uint64:
		if n > math.MaxInt64 {
			return 0, false
		}
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return i, true
	case float64:
		if n != math.Trunc(n) || n < math.MinInt64 || n > math.MaxInt64 {
			return 0, false
		}
		return int64(n), true
	}
	return 0, false
}
