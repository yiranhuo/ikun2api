package slotkernel

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

type fakeCragBackend struct {
	healthy  bool
	stopped  bool
	submits  []BackendRequest
	events   []StreamEvent
	stopErr  error
	startCfg EffectiveSlotConfig
}

var _ SlotBackend = (*fakeCragBackend)(nil)

func (b *fakeCragBackend) Submit(_ context.Context, req BackendRequest) (EventStream, error) {
	b.submits = append(b.submits, req)
	return &fakeCragStream{events: b.events}, nil
}

func (b *fakeCragBackend) Healthy() bool { return b.healthy }

func (b *fakeCragBackend) Stop(_ context.Context) error {
	b.stopped = true
	return b.stopErr
}

type fakeCragStream struct {
	events []StreamEvent
	closed bool
}

var _ EventStream = (*fakeCragStream)(nil)

func (s *fakeCragStream) Recv() (StreamEvent, error) {
	if len(s.events) == 0 {
		return StreamEvent{}, io.EOF
	}
	ev := s.events[0]
	s.events = s.events[1:]
	return ev, nil
}

func (s *fakeCragStream) Close() error {
	s.closed = true
	return nil
}

func TestCragAdapter_NoFactoryReturnsErrNotAvailable(t *testing.T) {
	cfg := EffectiveSlotConfig{SlotKernelSettings: *DefaultSlotKernelSettings(), AccountID: 7, Source: "global"}
	ctx := context.Background()

	// 有结构体但没注入工厂。
	adapter := &CragAdapter{}
	backend, err := adapter.Start(ctx, cfg)
	require.ErrorIs(t, err, ErrCragNotAvailable)
	require.Nil(t, backend)
	require.ErrorContains(t, err, "authorization closed")

	// nil 接收者同样 fail-closed。
	var nilAdapter *CragAdapter
	backend, err = nilAdapter.Start(ctx, cfg)
	require.ErrorIs(t, err, ErrCragNotAvailable)
	require.Nil(t, backend)

	// 零值结构体（非指针）走值方法集自动取址。
	zero := CragAdapter{}
	backend, err = zero.Start(ctx, cfg)
	require.ErrorIs(t, err, ErrCragNotAvailable)
	require.Nil(t, backend)
}

func TestCragAdapter_FactoryUsed(t *testing.T) {
	cfg := EffectiveSlotConfig{SlotKernelSettings: *DefaultSlotKernelSettings(), AccountID: 42, Source: "account"}
	cfg.Observability.MetricsPrefix = "custom_"
	ctx := context.Background()

	fake := &fakeCragBackend{healthy: true, events: []StreamEvent{{Seq: 1, Type: "assistant"}}}
	calls := 0
	adapter := &CragAdapter{StartFn: func(ctx context.Context, got EffectiveSlotConfig) (SlotBackend, error) {
		calls++
		require.Equal(t, ctx, context.Background())
		require.Equal(t, cfg, got)
		return fake, nil
	}}

	backend, err := adapter.Start(ctx, cfg)
	require.NoError(t, err)
	require.Same(t, fake, backend)
	require.Equal(t, 1, calls)
	require.True(t, backend.Healthy())

	// 通过接口可正常提交与消费事件流。
	stream, err := backend.Submit(ctx, BackendRequest{AccountID: 42, Model: "claude-opus-4-5", Frame: []byte("frame"), SessionID: "sess-1"})
	require.NoError(t, err)
	ev, err := stream.Recv()
	require.NoError(t, err)
	require.Equal(t, 1, ev.Seq)
	require.Equal(t, "assistant", ev.Type)
	_, err = stream.Recv()
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, stream.Close())
	require.Len(t, fake.submits, 1)
	require.Equal(t, int64(42), fake.submits[0].AccountID)
	require.Equal(t, []byte("frame"), fake.submits[0].Frame)
	require.Equal(t, "sess-1", fake.submits[0].SessionID)
	require.NoError(t, backend.Stop(ctx))
	require.True(t, fake.stopped)

	// 工厂返回错误原样透传。
	boom := errors.New("boom")
	adapter = &CragAdapter{StartFn: func(context.Context, EffectiveSlotConfig) (SlotBackend, error) {
		return nil, boom
	}}
	backend, err = adapter.Start(ctx, cfg)
	require.ErrorIs(t, err, boom)
	require.Nil(t, backend)

	// 工厂返回 (nil, nil) 仍按不可用处理。
	adapter = &CragAdapter{StartFn: func(context.Context, EffectiveSlotConfig) (SlotBackend, error) {
		return nil, nil
	}}
	backend, err = adapter.Start(ctx, cfg)
	require.ErrorIs(t, err, ErrCragNotAvailable)
	require.Nil(t, backend)
}
