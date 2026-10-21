// Command api is the public HTTP API: auth, users and sellers.
package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	"github.com/dericbi/sokofiti/backend/internal/emit"
	"github.com/dericbi/sokofiti/backend/internal/listing"
	"github.com/dericbi/sokofiti/backend/internal/sms"
	"github.com/dericbi/sokofiti/backend/internal/store"
	"github.com/dericbi/sokofiti/backend/migrations"
)

func main() {
	log := config.Logger("api")
	die := func(msg string, err error) { log.Error(msg, "err", err); os.Exit(2) }

	env, err := config.Required("DATABASE_URL", "REDIS_URL", "INGEST_URL", "SOKO_SIGNING_KEY", "JWT_SECRET", "OTP_PEPPER",
		"S3_ENDPOINT", "S3_BUCKET", "S3_ACCESS_KEY", "S3_SECRET_KEY")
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
	blobs := &blob.S3{Endpoint: env["S3_ENDPOINT"], Region: config.Default("S3_REGION", "us-east-1"), Bucket: env["S3_BUCKET"],
		AccessKey: env["S3_ACCESS_KEY"], SecretKey: env["S3_SECRET_KEY"], Now: time.Now}
	srv := &api.Server{
		Store: st, Redis: rdb, Tokens: tokens, Sessions: auth.NewSessions(rdb), OTP: otp, Limiter: auth.NewLimiter(rdb),
		Emitter: &emit.Emitter{URL: env["INGEST_URL"], Key: ed25519.PrivateKey(key), KeyID: config.Default("SIGNING_KEY_ID", "dev"),
			Client: &http.Client{Timeout: 4 * time.Second}, Now: time.Now},
		Nonces: capture.NewNonces(rdb, time.Now), Attest: verifier, Blobs: blobs, Now: time.Now, Listings: policy,
		Log: log, TrustIPHeader: os.Getenv("TRUST_IP_HEADER"),
	}
	if err := config.Serve(ctx, config.Default("LISTEN_ADDR", ":8082"), srv.Routes(), log); err != nil {
		die("server", err)
	}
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
