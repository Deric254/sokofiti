// Command api is the public HTTP API: auth, users and sellers.
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dericbi/sokofiti/backend/internal/api"
	"github.com/dericbi/sokofiti/backend/internal/attest"
	"github.com/dericbi/sokofiti/backend/internal/auth"
	"github.com/dericbi/sokofiti/backend/internal/blob"
	"github.com/dericbi/sokofiti/backend/internal/capture"
	"github.com/dericbi/sokofiti/backend/internal/config"
	"github.com/dericbi/sokofiti/backend/internal/embed"
	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/enrich"
	"github.com/dericbi/sokofiti/backend/internal/listing"
	"github.com/dericbi/sokofiti/backend/internal/llm"
	"github.com/dericbi/sokofiti/backend/internal/mpesa"
	"github.com/dericbi/sokofiti/backend/internal/sms"
	"github.com/dericbi/sokofiti/backend/internal/store"
	"github.com/dericbi/sokofiti/backend/migrations"
)

func main() {
	log := config.Logger("api")
	die := func(msg string, err error) { log.Error(msg, "err", err); os.Exit(2) }

	env, err := config.Required("DATABASE_URL", "REDIS_URL", "INGEST_URL", "SOKO_SIGNING_KEY", "JWT_SECRET", "OTP_PEPPER")
	if err != nil {
		die("config", err)
	}
	key, err := base64.StdEncoding.DecodeString(env["SOKO_SIGNING_KEY"])
	if err != nil || len(key) != ed25519.PrivateKeySize {
		die("config", os.ErrInvalid)
	}
	ttl, err := time.ParseDuration(config.Default("ACCESS_TTL", "15m"))
	if err != nil || ttl < time.Minute || ttl > 24*time.Hour {
		die("config: ACCESS_TTL must be between 1m and 24h", os.ErrInvalid)
	}
	production := config.Default("APP_ENV", "development") == "production"

	var sender sms.Sender
	switch p := config.Default("SMS_PROVIDER", "log"); {
	case p == "africastalking":
		at, err := config.Required("AT_USERNAME", "AT_API_KEY")
		if err != nil {
			die("config", err)
		}
		sender = sms.AfricasTalking{Username: at["AT_USERNAME"], APIKey: at["AT_API_KEY"], SenderID: os.Getenv("AT_SENDER_ID")}
	case p == "log" && !production:
		sender = sms.Log{Log: log}
	default:
		die("config: SMS_PROVIDER must be africastalking in production (the log sender would leak codes)", os.ErrInvalid)
	}

	policy, err := listingPolicy(production)
	if err != nil {
		die("config", err)
	}

	var verifier attest.Verifier
	switch a := config.Default("ATTESTATION_PROVIDER", "dev"); {
	case a == "play_integrity":
		pi, err := playIntegrity(production)
		if err != nil {
			die("config", err)
		}
		verifier = pi
	case a == "dev" && !production:
		log.Warn("ATTESTATION_PROVIDER=dev: device attestation is NOT enforced (development only)")
		verifier = attest.Dev{}
	default:
		die("config: ATTESTATION_PROVIDER must be play_integrity (or dev, outside production)", os.ErrInvalid)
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

	tokens, err := auth.NewTokens(env["JWT_SECRET"], ttl, time.Now)
	if err != nil {
		die("config", err)
	}
	otp, err := auth.NewOTP(rdb, sender, env["OTP_PEPPER"])
	if err != nil {
		die("config", err)
	}
	// Search is optional per dependency: without an embedder it matches text, without an LLM it does
	// not parse the query. Neither is fatal. (Assigned only when non-nil: a nil *Chain stored in an
	// interface would look configured.)
	var embedder embed.Embedder
	if chain, err := embed.FromEnv(os.Getenv, log, time.Now, &http.Client{Timeout: 10 * time.Second}); err != nil {
		die("embedding config", err)
	} else if chain != nil {
		embedder = chain
	} else {
		log.Warn("EMBED_PROVIDERS unset: search uses text matching only")
	}
	parser, err := queryParser(log, rdb, production)
	if err != nil {
		die("llm config", err)
	}
	// Payments are optional: without MPESA_* the wallet can be read but top-ups and activation answer 503.
	var pay api.PaymentGateway
	daraja, callbackSecret, err := mpesa.FromEnv(os.Getenv, &http.Client{Timeout: 12 * time.Second}, time.Now)
	if err != nil {
		die("m-pesa config", err)
	}
	if daraja != nil {
		pay = daraja
	} else {
		log.Warn("MPESA_* unset: top-ups and shop activation are unavailable")
	}
	activationFee, err := kesCents("MPESA_ACTIVATION_FEE_KES", 100, 1, 10_000)
	if err != nil {
		die("config", err)
	}
	leadFee, err := kesCents("WALLET_LEAD_FEE_KES", 20, 1, 1_000)
	if err != nil {
		die("config", err)
	}
	internalToken := os.Getenv("INTERNAL_API_TOKEN")
	if internalToken != "" && len(internalToken) < 24 {
		die("config", errors.New("INTERNAL_API_TOKEN must be at least 24 characters"))
	}
	blobs, blobDesc, err := blob.Open(os.Getenv, production)
	if err != nil {
		die("config", err)
	}
	log.Info("image storage", "store", blobDesc)
	srv := &api.Server{
		Store: st, Redis: rdb, Tokens: tokens, Sessions: auth.NewSessions(rdb), OTP: otp, Limiter: auth.NewLimiter(rdb),
		Emitter: &emit.Emitter{URL: env["INGEST_URL"], Key: ed25519.PrivateKey(key), KeyID: config.Default("SIGNING_KEY_ID", "dev"),
			Client: &http.Client{Timeout: 4 * time.Second}, Now: time.Now},
		Nonces: capture.NewNonces(rdb, time.Now), Attest: verifier, Blobs: blobs, Now: time.Now, Listings: policy,
		Log: log, TrustIPHeader: os.Getenv("TRUST_IP_HEADER"), Embedder: embedder, Parser: parser,
		Pay: pay, CallbackSecret: callbackSecret, InternalToken: internalToken, ActivationFeeCents: activationFee, LeadFeeCents: leadFee,
	}
	if err := config.Serve(ctx, config.Default("LISTEN_ADDR", ":8082"), srv.Routes(), log); err != nil {
		die("server", err)
	}
}

// queryParser builds the LLM chain that turns a search request into attributes, from the same
// LLM_* variables as the verifier (and sharing its daily caps). It returns nil when no provider is
// usable; searches then run on the raw query.
func queryParser(log *slog.Logger, rdb *redis.Client, production bool) (enrich.Completer, error) {
	// No providers listed at all is a valid setup (search then runs on the raw query); only a mistaken
	// list (duplicates, unknown names, missing keys, all-free in production) is an error.
	if len(config.List(os.Getenv("LLM_PROVIDERS"))) == 0 {
		log.Warn("LLM_PROVIDERS unset: searches are not parsed into attributes")
		return nil, nil
	}
	allowFree := !production
	if v := os.Getenv("LLM_ALLOW_FREE"); v != "" {
		var err error
		if allowFree, err = strconv.ParseBool(v); err != nil {
			return nil, errors.New("LLM_ALLOW_FREE must be true or false")
		}
	}
	setup, err := llm.FromEnv(os.Getenv, allowFree, &http.Client{Timeout: 10 * time.Second})
	if err != nil {
		return nil, err
	}
	for _, name := range setup.Skipped {
		log.Warn("free-tier llm provider disabled (LLM_ALLOW_FREE=false)", "provider", name)
	}
	if len(setup.Providers) == 0 {
		log.Warn("no usable LLM provider: searches are not parsed into attributes")
		return nil, nil
	}
	chain, err := llm.NewChain(setup.Providers, &llm.RedisCaps{RDB: rdb, Limits: setup.Limits, Now: time.Now}, log, time.Now)
	if err != nil {
		return nil, err
	}
	return chain, nil
}

// playIntegrity builds the Google verifier from PLAY_* variables. In production the app signing
// certificate digest is mandatory, otherwise any app signed by anyone passes the package check.
func playIntegrity(production bool) (*attest.PlayIntegrity, error) {
	env, err := config.Required("PLAY_PACKAGE_NAME", "PLAY_SERVICE_ACCOUNT_FILE")
	if err != nil {
		return nil, err
	}
	cert := os.Getenv("PLAY_CERT_SHA256")
	if production && cert == "" {
		return nil, errors.New("PLAY_CERT_SHA256 is required in production")
	}
	raw, err := os.ReadFile(env["PLAY_SERVICE_ACCOUNT_FILE"])
	if err != nil {
		return nil, err
	}
	pi := &attest.PlayIntegrity{PackageName: env["PLAY_PACKAGE_NAME"], CertSHA256: cert, Now: time.Now}
	if err := json.Unmarshal(raw, &pi.Account); err != nil {
		return nil, err
	}
	return pi, pi.Init()
}

// listingPolicy reads the listing rules. Publishing requires an activated shop in production; in
// development it is off so the marketplace can be exercised before payments (Week 9) exist.
func listingPolicy(production bool) (listing.Config, error) {
	markups, err := listing.ParseMarkups(os.Getenv("MARKUP_BY_CATEGORY"))
	if err != nil {
		return listing.Config{}, err
	}
	days := 30
	if v := os.Getenv("LISTING_TTL_DAYS"); v != "" {
		if days, err = strconv.Atoi(v); err != nil || days < 1 || days > 365 {
			return listing.Config{}, errors.New("LISTING_TTL_DAYS must be a whole number from 1 to 365")
		}
	}
	require := production
	if v := os.Getenv("REQUIRE_VERIFIED_SELLER"); v != "" {
		if require, err = strconv.ParseBool(v); err != nil {
			return listing.Config{}, errors.New("REQUIRE_VERIFIED_SELLER must be true or false")
		}
	}
	return listing.Config{Markups: markups, TTL: time.Duration(days) * 24 * time.Hour, RequireVerifiedSeller: require}, nil
}

// kesCents reads a whole-shilling amount from the environment and returns it in cents.
func kesCents(name string, def, lo, hi int64) (int64, error) {
	v := config.Default(name, strconv.FormatInt(def, 10))
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%s must be a whole number of shillings between %d and %d", name, lo, hi)
	}
	return n * 100, nil
}
