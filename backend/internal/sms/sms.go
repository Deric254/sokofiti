// Package sms sends text messages. Senders are pluggable; production uses Africa's Talking.
package sms

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Sender interface {
	Send(ctx context.Context, to, message string) error
}

// Log writes messages to the log instead of sending them. DEVELOPMENT ONLY: it exposes OTP codes.
type Log struct{ Log *slog.Logger }

func (l Log) Send(_ context.Context, to, message string) error {
	l.Log.Warn("sms (dev sender, not delivered)", "to", to, "message", message)
	return nil
}

// AfricasTalking sends through the Africa's Talking bulk SMS API.
type AfricasTalking struct {
	Username, APIKey, SenderID string
	Endpoint                   string // defaults to the production endpoint
	Client                     *http.Client
}

const atEndpoint = "https://api.africastalking.com/version1/messaging"

func (a AfricasTalking) Send(ctx context.Context, to, message string) error {
	endpoint, client := a.Endpoint, a.Client
	if endpoint == "" {
		endpoint = atEndpoint
	}
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	form := url.Values{"username": {a.Username}, "to": {to}, "message": {message}}
	if a.SenderID != "" {
		form.Set("from", a.SenderID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("apiKey", a.APIKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("sms: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("sms: provider returned %d", resp.StatusCode)
	}
	var out struct {
		SMSMessageData struct {
			Recipients []struct {
				StatusCode int    `json:"statusCode"`
				Status     string `json:"status"`
			} `json:"Recipients"`
		} `json:"SMSMessageData"`
	}
	if err := json.Unmarshal(body, &out); err != nil || len(out.SMSMessageData.Recipients) == 0 {
		return fmt.Errorf("sms: unexpected provider response")
	}
	// 100 Processed, 101 Sent, 102 Queued are success; anything else is a delivery failure.
	if c := out.SMSMessageData.Recipients[0].StatusCode; c < 100 || c > 102 {
		return fmt.Errorf("sms: provider rejected message: %s", out.SMSMessageData.Recipients[0].Status)
	}
	return nil
}
