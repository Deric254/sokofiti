// Command ingest is the event log's HTTP front door: POST /v1/events.
package main

import (
	"os"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/config"
	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/ingest"
)

func main() {
	log := config.Logger("ingest")
	env, err := config.Required("KAFKA_BROKERS", "INGEST_KEYS")
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(2)
	}
	keys, err := event.ParseKeyring(env["INGEST_KEYS"])
	if err != nil {
		log.Error("config", "err", err)
		os.Exit(2)
	}
	pub, err := bus.NewKafkaPublisher(config.List(env["KAFKA_BROKERS"]), config.Default("EVENTS_TOPIC", "events"))
	if err != nil {
		log.Error("kafka", "err", err)
		os.Exit(1)
	}
	defer pub.Close()

	ctx, stop := config.SignalContext()
	defer stop()
	h := &ingest.Handler{Keys: keys, Pub: pub, Log: log, Now: time.Now}
	if err := config.Serve(ctx, config.Default("LISTEN_ADDR", ":8080"), h.Routes(), log); err != nil {
		log.Error("server", "err", err)
		os.Exit(1)
	}
}
