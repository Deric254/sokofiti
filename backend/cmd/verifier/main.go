// Command verifier consumes capture.accepted events, runs the vision and LLM checks, and emits
// capture.verified. Run as many replicas as the topic has partitions.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dericbi/sokofiti/backend/internal/blob"
	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/config"
	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/llm"
	"github.com/dericbi/sokofiti/backend/internal/store"
	"github.com/dericbi/sokofiti/backend/internal/verify"
	"github.com/dericbi/sokofiti/backend/internal/vision"
	"github.com/dericbi/sokofiti/backend/migrations"
)

func main() {
	log := config.Logger("verifier")
	die := func(msg string, err error) { log.Error(msg, "err", err); os.Exit(2) }

	env, err := config.Required("DATABASE_URL", "REDIS_URL", "KAFKA_BROKERS", "INGEST_URL", "SOKO_SIGNING_KEY",
		"S3_ENDPOINT", "S3_BUCKET", "S3_ACCESS_KEY", "S3_SECRET_KEY")
	if err != nil {
		die("config", err)
	}
	key, err := base64.StdEncoding.DecodeString(env["SOKO_SIGNING_KEY"])
	if err != nil || len(key) != ed25519.PrivateKeySize {
		die("config: SOKO_SIGNING_KEY is invalid", os.ErrInvalid)
	}
	production := config.Default("APP_ENV", "development") == "production"

	// Free-tier LLM providers are on in development and off in production unless explicitly
	// enabled: free tiers commonly allow the provider to train on submitted images.
	allowFree := !production
	if v := os.Getenv("LLM_ALLOW_FREE"); v != "" {
		if allowFree, err = strconv.ParseBool(v); err != nil {
			die("config: LLM_ALLOW_FREE must be true or false", err)
		}
	}
	setup, err := llm.FromEnv(os.Getenv, allowFree, &http.Client{Timeout: 45 * time.Second})
	if err != nil {
		die("llm config", err)
	}
	for _, name := range setup.Skipped {
		log.Warn("free-tier llm provider disabled (LLM_ALLOW_FREE=false)", "provider", name)
	}
	for i, p := range setup.Providers {
		log.Info("llm provider", "priority", i+1, "name", p.Name(), "tier", p.Tier(), "model", p.Model(), "daily_limit", setup.Limits[p.Name()])
	}

	var runner vision.Runner
	var classNames []string
	if url := os.Getenv("MODEL_RUNNER_URL"); url != "" {
		runner, classNames = &vision.HTTPRunner{BaseURL: url}, vision.COCONames
		if f := os.Getenv("YOLO_CLASSES_FILE"); f != "" {
			raw, err := os.ReadFile(f)
			if err != nil {
				die("YOLO_CLASSES_FILE", err)
			}
			if classNames, err = vision.LoadClassNames(raw); err != nil {
				die("YOLO_CLASSES_FILE", err)
			}
		}
	} else {
		log.Warn("MODEL_RUNNER_URL unset: only the heuristic screen check runs; no object-consistency check (allowed until the models are deployed)")
	}

	ctx, stop := config.SignalContext()
	defer stop()

	st, err := store.Open(ctx, env["DATABASE_URL"])
	if err != nil {
		die("database", err)
	}
	defer st.Close()
	if err := st.Migrate(ctx, migrations.FS); err != nil {
		die("migrate", err)
	}
	opt, err := redis.ParseURL(env["REDIS_URL"])
	if err != nil {
		die("redis url", err)
	}
	rdb := redis.NewClient(opt)
	defer rdb.Close()

	chain, err := llm.NewChain(setup.Providers, &llm.RedisCaps{RDB: rdb, Limits: setup.Limits, Now: time.Now}, log, time.Now)
	if err != nil {
		die("llm chain", err)
	}
	svc := &verify.Service{
		Pipeline: &verify.Pipeline{
			Blobs: &blob.S3{Endpoint: env["S3_ENDPOINT"], Region: config.Default("S3_REGION", "us-east-1"), Bucket: env["S3_BUCKET"],
				AccessKey: env["S3_ACCESS_KEY"], SecretKey: env["S3_SECRET_KEY"], Now: time.Now},
			Runner: runner, Enricher: chain, ClassNames: classNames, Log: log, Now: time.Now,
		},
		State: st,
		Emitter: &emit.Emitter{URL: env["INGEST_URL"], Key: ed25519.PrivateKey(key), KeyID: config.Default("SIGNING_KEY_ID", "dev"),
			Client: &http.Client{Timeout: 4 * time.Second}, Now: time.Now},
		Claim: func(ctx context.Context, k string, ttl time.Duration) (bool, error) {
			return rdb.SetNX(ctx, "claim:"+k, 1, ttl).Result()
		},
		Log: log, Now: time.Now,
	}

	retry, err := time.ParseDuration(config.Default("RETRY_INTERVAL", "30s"))
	if err != nil || retry < time.Second {
		die("config: RETRY_INTERVAL must be a duration of at least 1s", os.ErrInvalid)
	}
	topic := config.Default("EVENTS_TOPIC", "events")
	cons, err := bus.NewKafkaConsumer(config.List(env["KAFKA_BROKERS"]), topic,
		config.Default("CONSUMER_GROUP", "verifier"), config.Default("DLQ_TOPIC", topic+".verifier.dlq"), log)
	if err != nil {
		die("kafka", err)
	}
	defer cons.Close()

	go svc.RunRetries(ctx, retry)
	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
		mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
			if st.DB.PingContext(r.Context()) != nil || rdb.Ping(r.Context()).Err() != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		})
		if err := config.Serve(ctx, config.Default("LISTEN_ADDR", ":8083"), mux, log); err != nil {
			log.Error("server", "err", err)
			stop()
		}
	}()

	log.Info("consuming", "topic", topic)
	if err := cons.Run(ctx, svc.Handle); err != nil {
		die("consumer", err)
	}
}
