// Command scheduler runs periodic platform jobs. Today: expiring listings whose term has ended.
// Safe to run several replicas.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"os"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dericbi/sokofiti/backend/internal/config"
	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/lifecycle"
	"github.com/dericbi/sokofiti/backend/internal/store"
	"github.com/dericbi/sokofiti/backend/migrations"
)

func main() {
	log := config.Logger("scheduler")
	die := func(msg string, err error) { log.Error(msg, "err", err); os.Exit(2) }

	env, err := config.Required("DATABASE_URL", "REDIS_URL", "INGEST_URL", "SOKO_SIGNING_KEY")
	if err != nil {
		die("config", err)
	}
	key, err := base64.StdEncoding.DecodeString(env["SOKO_SIGNING_KEY"])
	if err != nil || len(key) != ed25519.PrivateKeySize {
		die("config: SOKO_SIGNING_KEY is invalid", os.ErrInvalid)
	}
	every, err := time.ParseDuration(config.Default("SCHEDULER_INTERVAL", "60s"))
	if err != nil || every < time.Second {
		die("config: SCHEDULER_INTERVAL must be a duration of at least 1s", os.ErrInvalid)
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

	svc := &lifecycle.Service{
		State: st,
		Emitter: &emit.Emitter{URL: env["INGEST_URL"], Key: ed25519.PrivateKey(key), KeyID: config.Default("SIGNING_KEY_ID", "dev"),
			Client: &http.Client{Timeout: 4 * time.Second}, Now: time.Now},
		Claim: func(ctx context.Context, k string, ttl time.Duration) (bool, error) {
			return rdb.SetNX(ctx, "claim:"+k, 1, ttl).Result()
		},
		Log: log, Now: time.Now,
	}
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
		if err := config.Serve(ctx, config.Default("LISTEN_ADDR", ":8084"), mux, log); err != nil {
			log.Error("server", "err", err)
			stop()
		}
	}()
	log.Info("running", "interval", every.String())
	svc.Run(ctx, every)
}
