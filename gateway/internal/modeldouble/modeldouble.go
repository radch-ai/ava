// Package modeldouble is an in-process model.BaseModel for tests: it
// answers each call from a scripted list and records what the caller
// sent. No HTTP, no SDK, no network.
package modeldouble

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/radch-ai/ava/backend"
)

// Mode is the call mode a recorded call used.
type Mode string

const (
	ModeStream   Mode = "stream"
	ModeGenerate Mode = "generate"
)

// Call is one recorded model call: the resolved endpoint, the input as
// given, and the tools bound through model.WithTools.
type Call struct {
	Model backend.ResolvedModel
	Mode  Mode
	Input []*schema.AgenticMessage
	Tools []*schema.ToolInfo
}

// ErrScriptExhausted is returned by a call past the script's last reply.
var ErrScriptExhausted = errors.New("modeldouble: no scripted reply left")

// Model is a scripted model.BaseModel. It is safe for concurrent calls.
type Model struct {
	mu     sync.Mutex
	script []Reply
	cursor int
	calls  []Call
	opened map[string]bool
	gates  map[string]chan struct{}
}

// New returns a Model scripted with replies, consumed in order.
func New(replies ...Reply) *Model {
	m := &Model{opened: map[string]bool{}, gates: map[string]chan struct{}{}}
	m.Load(replies...)
	return m
}

// Factory returns a ModelFactory that hands out m for every endpoint,
// bound to that endpoint so its protocol picks the terminal status.
func (m *Model) Factory() func(ctx context.Context, cfg backend.ResolvedModel) (model.BaseModel[*schema.AgenticMessage], error) {
	return func(_ context.Context, cfg backend.ResolvedModel) (model.BaseModel[*schema.AgenticMessage], error) {
		return &bound{m: m, cfg: cfg}, nil
	}
}

// Route returns a ModelFactory that picks a Model per resolved endpoint.
func Route(pick func(cfg backend.ResolvedModel) *Model) func(ctx context.Context, cfg backend.ResolvedModel) (model.BaseModel[*schema.AgenticMessage], error) {
	return func(_ context.Context, cfg backend.ResolvedModel) (model.BaseModel[*schema.AgenticMessage], error) {
		return &bound{m: pick(cfg), cfg: cfg}, nil
	}
}

// Load replaces the script; recording and open gates stay.
func (m *Model) Load(replies ...Reply) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.script = append([]Reply(nil), replies...)
	m.cursor = 0
}

// Calls returns the calls in arrival order.
func (m *Model) Calls() []Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Call(nil), m.calls...)
}

// CallCount returns how many calls have been recorded.
func (m *Model) CallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

// OpenGate opens gate now and for every later hold.
func (m *Model) OpenGate(gate string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opened[gate] = true
	if ch, ok := m.gates[gate]; ok {
		close(ch)
		delete(m.gates, gate)
	}
}

// gate returns nil when gate is already open, else the channel a hold
// waits on.
func (m *Model) gate(gate string) chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.opened[gate] {
		return nil
	}
	ch, ok := m.gates[gate]
	if !ok {
		ch = make(chan struct{})
		m.gates[gate] = ch
	}
	return ch
}

// wait blocks until gate opens or ctx ends.
func (m *Model) wait(ctx context.Context, gate string) error {
	if ch := m.gate(gate); ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// next records the call and takes the next reply from the script.
func (m *Model) next(cfg backend.ResolvedModel, mode Mode, input []*schema.AgenticMessage, opts []model.Option) (Reply, error) {
	tools := model.GetCommonOptions(nil, opts...).Tools
	m.mu.Lock()
	defer m.mu.Unlock()
	n := len(m.calls) + 1
	m.calls = append(m.calls, Call{Model: cfg, Mode: mode, Input: input, Tools: tools})
	if m.cursor >= len(m.script) {
		return Reply{}, fmt.Errorf("%w (call %d)", ErrScriptExhausted, n)
	}
	r := m.script[m.cursor]
	m.cursor++
	return r, nil
}

// Generate uses a zero endpoint (the OpenAI default statuses).
func (m *Model) Generate(ctx context.Context, input []*schema.AgenticMessage, opts ...model.Option) (*schema.AgenticMessage, error) {
	return (&bound{m: m}).Generate(ctx, input, opts...)
}

// Stream uses a zero endpoint (the OpenAI default statuses).
func (m *Model) Stream(ctx context.Context, input []*schema.AgenticMessage, opts ...model.Option) (*schema.StreamReader[*schema.AgenticMessage], error) {
	return (&bound{m: m}).Stream(ctx, input, opts...)
}

// bound is one Model bound to the resolved endpoint of one call.
type bound struct {
	m   *Model
	cfg backend.ResolvedModel
}

func (b *bound) Generate(ctx context.Context, input []*schema.AgenticMessage, opts ...model.Option) (*schema.AgenticMessage, error) {
	r, err := b.m.next(b.cfg, ModeGenerate, input, opts)
	if err != nil {
		return nil, err
	}
	if r.fail != nil {
		return nil, r.fail
	}
	var chunks []*schema.AgenticMessage
	for _, ev := range r.events(b.cfg) {
		switch {
		case ev.cut:
			if ev.msg != nil {
				chunks = append(chunks, ev.msg)
			}
			goto done
		case ev.hold != "":
			if err := b.m.wait(ctx, ev.hold); err != nil {
				return nil, err
			}
		default:
			chunks = append(chunks, ev.msg)
		}
	}
done:
	if len(chunks) == 0 {
		return nil, nil
	}
	return schema.ConcatAgenticMessages(chunks)
}

func (b *bound) Stream(ctx context.Context, input []*schema.AgenticMessage, opts ...model.Option) (*schema.StreamReader[*schema.AgenticMessage], error) {
	r, err := b.m.next(b.cfg, ModeStream, input, opts)
	if err != nil {
		return nil, err
	}
	if r.fail != nil {
		return nil, r.fail
	}
	events := r.events(b.cfg)
	sr, sw := schema.Pipe[*schema.AgenticMessage](len(events) + 1)
	go func() {
		defer sw.Close()
		for _, ev := range events {
			if ev.cut {
				if ev.msg != nil {
					sw.Send(ev.msg, nil)
				}
				return
			}
			if ev.hold != "" {
				if err := b.m.wait(ctx, ev.hold); err != nil {
					sw.Send(nil, err)
					return
				}
				continue
			}
			if sw.Send(ev.msg, nil) {
				return
			}
		}
	}()
	return sr, nil
}
