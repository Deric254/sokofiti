// Command sokotool is a developer CLI: generate signing keys and sign events.
//
//	sokotool keygen
//	sokotool sign <type> <subject-uuid> '<payload-json>'   (reads SOKO_SIGNING_KEY)
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/event"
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
	default:
		usage()
	}
}

func usage()           { fatal("usage: sokotool keygen | sokotool sign <type> <subject-uuid> '<payload-json>'") }
func fatal(msg string) { fmt.Fprintln(os.Stderr, msg); os.Exit(2) }
func check(err error) {
	if err != nil {
		fatal(err.Error())
	}
}
