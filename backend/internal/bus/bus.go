// Package bus abstracts the Kafka-compatible log (Redpanda) behind small interfaces.
package bus

import (
	"context"
	"errors"
)

// Publisher appends keyed messages to the log. Publish returns only after the broker acknowledged.
type Publisher interface {
	Publish(ctx context.Context, key string, value []byte) error
	Ping(ctx context.Context) error
	Close()
}

// Handler processes one message. Return Permanent(err) for messages that can never succeed
// (they are parked in the dead-letter topic); any other error is retried.
type Handler func(ctx context.Context, key, value []byte) error

// Consumer delivers messages to a Handler at-least-once, committing only after success.
type Consumer interface {
	Run(ctx context.Context, h Handler) error
	Close()
}

type permanentError struct{ err error }

func (p permanentError) Error() string { return p.err.Error() }
func (p permanentError) Unwrap() error { return p.err }

// Permanent marks err as non-retryable.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err}
}

func IsPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}
