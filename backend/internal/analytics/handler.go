package analytics

import (
	"context"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/event"
)

// Writer is where rows go.
type Writer interface {
	Insert(ctx context.Context, rows []Row) error
}

// Handler adapts a Writer to a bus.Handler. An event that is not a valid event can never be written and is
// dead-lettered; a ClickHouse failure is retried by the consumer.
func Handler(w Writer, now func() time.Time) bus.Handler {
	return func(ctx context.Context, _, value []byte) error {
		e, err := event.Parse(value, now())
		if err != nil {
			return bus.Permanent(err)
		}
		return w.Insert(ctx, []Row{Project(e)})
	}
}
