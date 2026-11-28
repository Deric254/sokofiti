// Command analytics copies the event log into ClickHouse (without personal data) for the dashboards.
package main

import (
	"net/http"
	"os"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/analytics"
	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/config"
)

func main() {
	log := config.Logger("analytics")
	env, err := config.Required("KAFKA_BROKERS", "CLICKHOUSE_URL")
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(2)
	}
	ctx, stop := config.SignalContext()
	defer stop()

	ch, err := analytics.New(env["CLICKHOUSE_URL"], os.Getenv("CLICKHOUSE_USER"), os.Getenv("CLICKHOUSE_PASSWORD"),
		config.Default("CLICKHOUSE_DATABASE", "sokofiti"), &http.Client{Timeout: 30 * time.Second})
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(2)
	}
	if err := ch.EnsureSchema(ctx); err != nil {
		log.Error("clickhouse schema", "err", err)
		os.Exit(1)
	}

	topic := config.Default("EVENTS_TOPIC", "events")
	cons, err := bus.NewKafkaConsumer(config.List(env["KAFKA_BROKERS"]), topic,
		config.Default("CONSUMER_GROUP", "analytics"), config.Default("DLQ_TOPIC", topic+".analytics.dlq"), log)
	if err != nil {
		log.Error("kafka", "err", err)
		os.Exit(1)
	}
	defer cons.Close()

	go func() {
		if err := config.Serve(ctx, config.Default("LISTEN_ADDR", ":8085"), health(), log); err != nil {
			log.Error("server", "err", err)
			stop()
		}
	}()
	log.Info("copying events to ClickHouse", "topic", topic)
	if err := cons.Run(ctx, analytics.Handler(ch, time.Now)); err != nil {
		log.Error("consumer", "err", err)
		os.Exit(1)
	}
	log.Info("stopped")
}

func health() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return mux
}
