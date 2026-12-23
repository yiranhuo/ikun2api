package slotkernel

import (
	"context"
	"errors"
)

// ErrCragNotAvailable 表示请求的后端模式（CRAG）没有可用实现：
// CRAG 是需授权的闭源内核，本仓库未获授权，v1 一律拒绝，除非显式注入 StartFn。
var ErrCragNotAvailable = errors.New("slotkernel: crag backend not available (authorization closed)")

// SlotBackend 抽象「跑一个原生 Claude Code 槽的一轮 turn」的后端。
// 目前由进程槽内核实现；将来若拿到 CRAG 授权，可由 CragAdapter 产出实现。
type SlotBackend interface {
	// Submit 提交一轮请求并返回事件流。
	Submit(ctx context.Context, req BackendRequest) (EventStream, error)
	// Healthy 报告后端当前是否可服务。
	Healthy() bool
	// Stop 停止后端并释放资源。
	Stop(ctx context.Context) error
}

// BackendRequest 是提交给 SlotBackend 的一轮请求（与具体线路解耦的帧）。
type BackendRequest struct {
	AccountID int64
	Model     string
	Frame     []byte
	SessionID string
}

// EventStream 是后端吐出的事件流；Recv 返回 io.EOF 表示正常结束。
type EventStream interface {
	Recv() (StreamEvent, error)
	Close() error
}

// CragAdapter 是将来取得 CRAG 授权后的接入点（设计 §3：CRAG 不启用）。
// v1 不内置任何 CRAG 实现：StartFn 为 nil（或 nil 接收者）时 Start 返回 ErrCragNotAvailable。
// 测试或将来拿到授权时，通过 StartFn 注入具体工厂。
type CragAdapter struct {
	StartFn func(ctx context.Context, cfg EffectiveSlotConfig) (SlotBackend, error)
}

// Start 启动一个 CRAG 后端。没有注入工厂时 fail-closed 返回 ErrCragNotAvailable；
// 工厂返回 (nil, nil) 同样按不可用处理，避免调用方拿到 nil 后端。
func (c *CragAdapter) Start(ctx context.Context, cfg EffectiveSlotConfig) (SlotBackend, error) {
	if c == nil || c.StartFn == nil {
		return nil, ErrCragNotAvailable
	}
	backend, err := c.StartFn(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if backend == nil {
		return nil, ErrCragNotAvailable
	}
	return backend, nil
}

// compile-time 断言：CragAdapter 满足将来 SlotBackend 工厂的接口形态（同签名自检）。
var _ interface {
	Start(ctx context.Context, cfg EffectiveSlotConfig) (SlotBackend, error)
} = (*CragAdapter)(nil)
