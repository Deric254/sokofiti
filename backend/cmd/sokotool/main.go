// Command sokotool is a developer CLI: generate signing keys and sign events.
//
//	sokotool keygen
//	sokotool sign <type> <subject-uuid> '<payload-json>'   (reads SOKO_SIGNING_KEY)
//	sokotool invariants                                    (reads DATABASE_URL; exit 1 if any rule is broken)
//	sokotool register-c2b <shortcode>                      (reads MPESA_*; registers where Safaricom reports payments to that till)
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
	"github.com/dericbi/sokofiti/backend/internal/invariants"
	"github.com/dericbi/sokofiti/backend/internal/mpesa"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "keygen":
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		check(err)
		fmt.Printf("INGEST_KEYS=dev:%s\nSOKO_SIGNING_KEY=%s\n",
			base64.StdEncoding.EncodeToString(pub), base64.StdEncoding.EncodeToString(priv))
	case "sign":
		if len(os.Args) != 5 {
			usage()
		}
		key, err := base64.StdEncoding.DecodeString(os.Getenv("SOKO_SIGNING_KEY"))
		if err != nil || len(key) != ed25519.PrivateKeySize {
			fatal("SOKO_SIGNING_KEY is missing or invalid; run `sokotool keygen`")
		}
		var payload json.RawMessage = []byte(os.Args[4])
		if !json.Valid(payload) {
			fatal("payload is not valid JSON")
		}
		actor := event.NewUUID()
		_, raw, err := event.Build(ed25519.PrivateKey(key), "dev", os.Args[2],
			event.Actor{ID: actor, Role: "system"}, event.Subject{ID: os.Args[3], Type: "entity"}, payload, time.Now())
		check(err)
		fmt.Println(string(raw))
	case "register-c2b":
		if len(os.Args) != 3 {
			usage()
		}
		client, _, err := mpesa.FromEnv(os.Getenv, &http.Client{Timeout: 20 * time.Second}, time.Now)
		check(err)
		if client == nil {
			fatal("MPESA_* is not set")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		check(client.RegisterC2B(ctx, os.Args[2]))
		fmt.Println("registered: Safaricom will report payments to", os.Args[2], "at your callback URLs")
	case "invariants":
		url := os.Getenv("DATABASE_URL")
		if url == "" {
			fatal("DATABASE_URL is not set")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		st, err := store.Open(ctx, url)
		check(err)
		defer st.Close()
		bad, err := invariants.Check(ctx, st)
		check(err)
		if len(bad) == 0 {
			fmt.Printf("invariants: all %d checks hold\n", len(invariants.Names()))
			return
		}
		for _, v := range bad {
			fmt.Println("VIOLATION", v)
		}
		fmt.Fprintf(os.Stderr, "invariants: %d violation(s)\n", len(bad))
		os.Exit(1)
	default:
		usage()
	}
}

func usage() {
	fatal("usage: sokotool keygen | sokotool sign <type> <subject-uuid> '<payload-json>' | sokotool register-c2b <shortcode> | sokotool invariants (reads DATABASE_URL; exit 1 on any violation)")
}
func fatal(msg string) { fmt.Fprintln(os.Stderr, msg); os.Exit(2) }
func check(err error) {
	if err != nil {
		fatal(err.Error())
	}
}
