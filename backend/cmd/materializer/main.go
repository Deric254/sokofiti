// Command materializer consumes the event log and maintains derived state in CockroachDB.
package main

import (
	"os"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/config"
	"github.com/dericbi/sokofiti/backend/internal/materialize"
	"github.com/dericbi/sokofiti/backend/internal/store"
	"github.com/dericbi/sokofiti/backend/migrations"
)

func main() {
	log := config.Logger("materializer")
	env, err := config.Required("DATABASE_URL", "KAFKA_BROKERS", "INTERNAL_API_TOKEN")
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(2)
	}
	if len(env["INTERNAL_API_TOKEN"]) < 24 {
		log.Error("config", "err", "INTERNAL_API_TOKEN must be at least 24 characters")
		os.Exit(2)
	}
	ctx, stop := config.SignalContext()
	defer stop()

	st, err := store.Open(ctx, env["DATABASE_URL"])
	if err != nil {
		log.Error("database", "err", err)
		os.Exit(1)
	}
	defer st.Close()
	if err := st.Migrate(ctx, migrations.FS); err != nil {
		log.Error("migrate", "err", err)
		os.Exit(1)
	}

	topic := config.Default("EVENTS_TOPIC", "events")
	cons, err := bus.NewKafkaConsumer(config.List(env["KAFKA_BROKERS"]), topic,
		config.Default("CONSUMER_GROUP", "materializer"), config.Default("DLQ_TOPIC", topic+".dlq"), log)
	if err != nil {
		log.Error("kafka", "err", err)
		os.Exit(1)
	}
	defer cons.Close()

	go func() {
		api := &materialize.API{Store: st, Token: env["INTERNAL_API_TOKEN"], Ready: st.DB.PingContext}
		if err := config.Serve(ctx, config.Default("LISTEN_ADDR", ":8081"), api.Routes(), log); err != nil {
			log.Error("server", "err", err)
			stop()
		}
	}()

	log.Info("consuming", "topic", topic)
	if err := cons.Run(ctx, materialize.Handler(st, log, time.Now)); err != nil {
		log.Error("consumer", "err", err)
		os.Exit(1)
	}
	log.Info("stopped")
}
