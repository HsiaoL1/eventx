package eventx

import (
	"log/slog"
	"reflect"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

// defaultMaxConcurrency 单个发射器默认允许同时执行的监听器数量上限
const defaultMaxConcurrency = 64

// GlobalEmitter 全局事件发射器实例
// 使用包级变量初始化，避免依赖多个 init 函数的执行顺序
var GlobalEmitter = NewEventEmitter()

// EventHandler 定义事件处理函数的类型
type EventHandler func(data any)

// listener 保存单个监听器的注册信息
type listener struct {
	id      uint64
	event   string
	handler EventHandler
	match   EventHandler // 用于 Off 时匹配注册时传入的处理函数
	once    *atomic.Bool // 非 nil 表示一次性监听器
}

// EventEmitter 事件发射器
type EventEmitter struct {
	listeners map[string][]*listener
	nextID    uint64
	sem       chan struct{} // 限制同时执行的监听器数量
	mu        sync.RWMutex
}

// NewEventEmitter 创建一个新的事件发射器
func NewEventEmitter() *EventEmitter {
	return &EventEmitter{
		listeners: make(map[string][]*listener),
		sem:       make(chan struct{}, defaultMaxConcurrency),
	}
}

// On 注册事件监听器
func (e *EventEmitter) On(event string, handler EventHandler) {
	if handler == nil {
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	e.nextID++
	e.listeners[event] = append(e.listeners[event], &listener{
		id:      e.nextID,
		event:   event,
		handler: handler,
		match:   handler,
	})
}

// Off 移除事件监听器
func (e *EventEmitter) Off(event string, handler EventHandler) {
	if handler == nil {
		return
	}

	target := reflect.ValueOf(handler).Pointer()

	e.mu.Lock()
	defer e.mu.Unlock()

	e.removeLocked(event, func(l *listener) bool {
		return reflect.ValueOf(l.match).Pointer() == target
	})
}

// Emit 触发事件
// 注意：data 会被同一个事件的所有监听器共享，监听器内应只读取而不要修改 data，避免并发读写导致 data race
func (e *EventEmitter) Emit(event string, data any) {
	e.mu.RLock()
	ls := e.listeners[event]
	if len(ls) == 0 {
		e.mu.RUnlock()
		return
	}
	// 拷贝一份监听器快照，避免持锁期间派发 goroutine
	snapshot := make([]*listener, len(ls))
	copy(snapshot, ls)
	e.mu.RUnlock()

	for _, l := range snapshot {
		go e.invoke(l, data)
	}
}

// invoke 在独立 goroutine 中执行监听器，负责一次性摘除与 panic 兜底
func (e *EventEmitter) invoke(l *listener, data any) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("eventx: handler panic recovered",
				"event", l.event,
				"panic", r,
				"stack", string(debug.Stack()))
		}
	}()

	if l.once != nil {
		// 只有抢到标志的 goroutine 才能执行，避免并发重复触发
		if !l.once.CompareAndSwap(false, true) {
			return
		}
		// 先摘除再执行，即使 handler panic 也不会残留
		e.mu.Lock()
		e.removeLocked(l.event, func(cur *listener) bool {
			return cur.id == l.id
		})
		e.mu.Unlock()
	}

	// 通过信号量限制并发执行数量，避免突发高频事件打爆下游
	e.sem <- struct{}{}
	defer func() { <-e.sem }()

	l.handler(data)
}

// removeLocked 在持有写锁的情况下移除第一个满足条件的监听器
func (e *EventEmitter) removeLocked(event string, match func(*listener) bool) {
	ls := e.listeners[event]
	for i, l := range ls {
		if !match(l) {
			continue
		}
		copy(ls[i:], ls[i+1:])
		ls[len(ls)-1] = nil
		ls = ls[:len(ls)-1]
		if len(ls) == 0 {
			delete(e.listeners, event)
		} else {
			e.listeners[event] = ls
		}
		return
	}
}

// Once 注册一次性事件监听器
func (e *EventEmitter) Once(event string, handler EventHandler) {
	if handler == nil {
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	e.nextID++
	e.listeners[event] = append(e.listeners[event], &listener{
		id:      e.nextID,
		event:   event,
		handler: handler,
		match:   handler,
		once:    &atomic.Bool{},
	})
}

// RemoveAllListeners 移除所有监听器
func (e *EventEmitter) RemoveAllListeners(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if event == "" {
		e.listeners = make(map[string][]*listener)
	} else {
		delete(e.listeners, event)
	}
}

// ListenerCount 获取监听器数量
func (e *EventEmitter) ListenerCount(event string) int {
	e.mu.RLock()
	defer e.mu.RUnlock()

	if handlers, exists := e.listeners[event]; exists {
		return len(handlers)
	}
	return 0
}
