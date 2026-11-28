package bus

import (
	"context"
	"sync"
)

// Message is a keyed log record.
type Message struct{ Key, Value []byte }

// Memory is an in-process log for tests. It implements Publisher and Consumer.
type Memory struct {
	mu   sync.Mutex
	ch   chan Message
	dlq  []Message
	fail error
}

func NewMemory() *Memory { return &Memory{ch: make(chan Message, 1024)} }

// FailPublish makes subsequent Publish calls return err (nil to recover).
func (m *Memory) FailPublish(err error) { m.mu.Lock(); m.fail = err; m.mu.Unlock() }

// DeadLetters returns messages the handler rejected permanently.
func (m *Memory) DeadLetters() []Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Message(nil), m.dlq...)
}

func (m *Memory) Publish(ctx context.Context, key string, value []byte) error {
	m.mu.Lock()
	err := m.fail
	m.mu.Unlock()
	if err != nil {
		return err
	}
	select {
	case m.ch <- Message{[]byte(key), value}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Memory) Ping(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fail
}
func (m *Memory) Close() {}

func (m *Memory) Run(ctx context.Context, h Handler) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg := <-m.ch:
			for {
				err := h(ctx, msg.Key, msg.Value)
				if err == nil {
					break
				}
				if IsPermanent(err) {
					m.mu.Lock()
					m.dlq = append(m.dlq, msg)
					m.mu.Unlock()
					break
				}
				if ctx.Err() != nil {
					return nil
				}
			}
		}
	}
}
