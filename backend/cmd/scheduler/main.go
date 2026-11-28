// Command scheduler runs periodic platform jobs: expiring listings whose term has ended and keeping
// listing embeddings current for semantic search, and the wallet jobs (payment reconciliation, releasing
// unclaimed lead-fee holds, the ledger invariant check) the eTIMS invoicing job, and the supply-demand gap engine.
// Safe to run several replicas.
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

	"github.com/dericbi/sokofiti/backend/internal/config"
	"github.com/dericbi/sokofiti/backend/internal/embed"
	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/etims"
	"github.com/dericbi/sokofiti/backend/internal/gap"
	"github.com/dericbi/sokofiti/backend/internal/indexer"
	"github.com/dericbi/sokofiti/backend/internal/invoicing"
	"github.com/dericbi/sokofiti/backend/internal/lifecycle"
	"github.com/dericbi/sokofiti/backend/internal/mpesa"
	"github.com/dericbi/sokofiti/backend/internal/store"
	"github.com/dericbi/sokofiti/backend/internal/wallet"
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

	if chain, err := embed.FromEnv(os.Getenv, log, time.Now, &http.Client{Timeout: 20 * time.Second}); err != nil {
		die("embedding config", err)
	} else if chain != nil {
		every, err := time.ParseDuration(config.Default("EMBED_INTERVAL", "30s"))
		if err != nil || every < time.Second {
			die("config: EMBED_INTERVAL must be a duration of at least 1s", os.ErrInvalid)
		}
		go (&indexer.Service{State: st, Embedder: chain, Log: log}).Run(ctx, every)
		log.Info("embedding indexer running", "model", chain.Model(), "interval", every.String())
	} else {
		log.Warn("EMBED_PROVIDERS unset: listings are not embedded; search uses text matching only")
	}

	emitter := &emit.Emitter{URL: env["INGEST_URL"], Key: ed25519.PrivateKey(key), KeyID: config.Default("SIGNING_KEY_ID", "dev"),
		Client: &http.Client{Timeout: 4 * time.Second}, Now: time.Now}
	claim := func(ctx context.Context, k string, ttl time.Duration) (bool, error) {
		return rdb.SetNX(ctx, "claim:"+k, 1, ttl).Result()
	}
	svc := &lifecycle.Service{State: st, Emitter: emitter, Claim: claim, Log: log, Now: time.Now}

	// Without M-Pesa credentials payments are not reconciled; holds and the ledger check still run.
	var gateway wallet.Gateway
	if daraja, _, err := mpesa.FromEnv(os.Getenv, &http.Client{Timeout: 12 * time.Second}, time.Now); err != nil {
		die("m-pesa config", err)
	} else if daraja != nil {
		gateway = daraja
	} else {
		log.Warn("MPESA_* unset: pending payments are not reconciled")
	}
	releaseEvery, err := time.ParseDuration(config.Default("WALLET_RELEASE_INTERVAL", "5m"))
	if err != nil || releaseEvery < time.Second {
		die("config: WALLET_RELEASE_INTERVAL must be a duration of at least 1s", os.ErrInvalid)
	}
	hourlyEvery, err := time.ParseDuration(config.Default("WALLET_HOURLY_INTERVAL", "1h"))
	if err != nil || hourlyEvery < time.Minute {
		die("config: WALLET_HOURLY_INTERVAL must be a duration of at least 1m", os.ErrInvalid)
	}
	// Without an integrator, invoices stay queued (and visible to shops as pending) until one is configured.
	if integrator, err := etims.FromEnv(os.Getenv, &http.Client{Timeout: 25 * time.Second}); err != nil {
		die("etims config", err)
	} else if integrator != nil {
		rate, err := strconv.ParseFloat(config.Default("ETIMS_TAX_RATE", "16"), 64)
		if err != nil || rate < 0 || rate > 100 {
			die("config: ETIMS_TAX_RATE must be a percentage between 0 and 100", os.ErrInvalid)
		}
		invEvery, err := time.ParseDuration(config.Default("ETIMS_FLUSH_INTERVAL", "60s"))
		if err != nil || invEvery < time.Second {
			die("config: ETIMS_FLUSH_INTERVAL must be a duration of at least 1s", os.ErrInvalid)
		}
		go (&invoicing.Service{State: st, Signer: integrator, Emitter: emitter, Claim: claim, Log: log, Now: time.Now, TaxRate: rate}).Run(ctx, invEvery)
		log.Info("eTIMS invoicing running", "interval", invEvery.String(), "tax_rate", rate)
	} else {
		log.Warn("ETIMS_INTEGRATOR_* unset: invoices are queued but not sent")
	}
	gapCfg := gap.DefaultConfig()
	var gapErr error
	if gapCfg.AlertIndex, gapErr = strconv.ParseFloat(config.Default("GAP_ALERT_INDEX", "0.7"), 64); gapErr != nil || gapCfg.AlertIndex <= -1 || gapCfg.AlertIndex >= 1 {
		die("config: GAP_ALERT_INDEX must be a number between -1 and 1", os.ErrInvalid)
	}
	if gapCfg.AlertDemand, gapErr = strconv.Atoi(config.Default("GAP_ALERT_DEMAND", "50")); gapErr != nil || gapCfg.AlertDemand < 0 {
		die("config: GAP_ALERT_DEMAND must be a non-negative whole number", os.ErrInvalid)
	}
	go (&gap.Service{State: st, Emitter: emitter, Claim: claim, Log: log, Now: time.Now, Cfg: gapCfg}).Run(ctx)
	go (&wallet.Service{State: st, Gateway: gateway, Emitter: emitter, Claim: claim, Log: log, Now: time.Now,
		QueryGap: 1100 * time.Millisecond}).Run(ctx, releaseEvery, hourlyEvery)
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
