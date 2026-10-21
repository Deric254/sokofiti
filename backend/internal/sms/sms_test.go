package sms

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAfricasTalking(t *testing.T) {
	var gotKey, gotTo string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotKey, gotTo = r.Header.Get("apiKey"), r.PostForm.Get("to")
		switch r.PostForm.Get("message") {
		case "ok":
			_, _ = w.Write([]byte(`{"SMSMessageData":{"Recipients":[{"statusCode":101,"status":"Success"}]}}`))
		case "rejected":
			_, _ = w.Write([]byte(`{"SMSMessageData":{"Recipients":[{"statusCode":403,"status":"InvalidPhoneNumber"}]}}`))
		case "garbage":
			_, _ = w.Write([]byte(`<html>`))
		default:
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	s := AfricasTalking{Username: "u", APIKey: "k", Endpoint: srv.URL}
	ctx := context.Background()

	if err := s.Send(ctx, "+254791360805", "ok"); err != nil || gotKey != "k" || gotTo != "+254791360805" {
		t.Fatalf("ok: %v key=%q to=%q", err, gotKey, gotTo)
	}
	for _, msg := range []string{"rejected", "garbage", "boom"} {
		if err := s.Send(ctx, "+254791360805", msg); err == nil {
			t.Errorf("%s: expected error", msg)
		}
	}
}
