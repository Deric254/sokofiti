package bus

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// KafkaPublisher publishes to a single topic with idempotent, all-ISR-acked writes.
type KafkaPublisher struct{ cl *kgo.Client }

func NewKafkaPublisher(brokers []string, topic string) (*KafkaPublisher, error) {
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.DefaultProduceTopic(topic),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProduceRequestTimeout(10*time.Second),
		kgo.RecordRetries(3),
	)
	if err != nil {
		return nil, fmt.Errorf("kafka producer: %w", err)
	}
	return &KafkaPublisher{cl}, nil
}

func (p *KafkaPublisher) Publish(ctx context.Context, key string, value []byte) error {
	return p.cl.ProduceSync(ctx, &kgo.Record{Key: []byte(key), Value: value}).FirstErr()
}

func (p *KafkaPublisher) Ping(ctx context.Context) error { return p.cl.Ping(ctx) }
func (p *KafkaPublisher) Close()                         { p.cl.Close() }

// KafkaConsumer is a consumer-group member that commits offsets only after the handler succeeds.
type KafkaConsumer struct {
	cl       *kgo.Client
	dlqTopic string
	log      *slog.Logger
}

func NewKafkaConsumer(brokers []string, topic, group, dlqTopic string, log *slog.Logger) (*KafkaConsumer, error) {
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ConsumerGroup(group),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.RequiredAcks(kgo.AllISRAcks()),
	)
	if err != nil {
		return nil, fmt.Errorf("kafka consumer: %w", err)
	}
	return &KafkaConsumer{cl, dlqTopic, log}, nil
}

func (c *KafkaConsumer) Run(ctx context.Context, h Handler) error {
	for {
		fetches := c.cl.PollFetches(ctx)
		if ctx.Err() != nil {
			return nil
		}
		fetches.EachError(func(t string, p int32, err error) {
			c.log.Error("fetch error", "topic", t, "partition", p, "err", err)
		})
		var done []*kgo.Record
		it := fetches.RecordIter()
		for !it.Done() {
			r := it.Next()
			if err := c.process(ctx, r, h); err != nil {
				c.cl.AllowRebalance()
				return nil // context cancelled mid-retry; uncommitted records are redelivered
			}
			done = append(done, r)
		}
		if len(done) > 0 {
			if err := c.cl.CommitRecords(ctx, done...); err != nil && ctx.Err() == nil {
				c.log.Error("commit failed; records will be redelivered", "err", err)
			}
		}
		c.cl.AllowRebalance()
	}
}

// process retries transient failures with backoff and parks permanent ones in the DLQ.
// It returns an error only when ctx is cancelled.
func (c *KafkaConsumer) process(ctx context.Context, r *kgo.Record, h Handler) error {
	backoff := 200 * time.Millisecond
	for {
		err := h(ctx, r.Key, r.Value)
		if err == nil {
			return nil
		}
		if IsPermanent(err) {
			c.log.Error("permanent failure; sending to dlq", "partition", r.Partition, "offset", r.Offset, "err", err)
			dlq := &kgo.Record{Topic: c.dlqTopic, Key: r.Key, Value: r.Value,
				Headers: []kgo.RecordHeader{{Key: "error", Value: []byte(err.Error())}}}
			if perr := c.cl.ProduceSync(ctx, dlq).FirstErr(); perr == nil {
				return nil
			} else {
				c.log.Error("dlq publish failed; retrying", "err", perr)
			}
		} else {
			c.log.Warn("transient failure; retrying", "partition", r.Partition, "offset", r.Offset, "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (c *KafkaConsumer) Close() { c.cl.Close() }
