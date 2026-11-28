package verify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/dericbi/sokofiti/backend/internal/blob"
	"github.com/dericbi/sokofiti/backend/internal/bus"
	"github.com/dericbi/sokofiti/backend/internal/capture/capturetest"
	"github.com/dericbi/sokofiti/backend/internal/llm"
	"github.com/dericbi/sokofiti/backend/internal/vision"
	"github.com/dericbi/sokofiti/backend/internal/vision/visiontest"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

var t0 = time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)

func llmJSON(category, sub string, conf float64) string {
	return fmt.Sprintf(`{"title":"Samsung 55 Inch Smart LED Television","description":"A 55 inch Samsung smart TV in working order. The screen is free of visible cracks.","category":%q,"subcategory":%q,"condition":"used_good","confidence":%v}`, category, sub, conf)
}

type completer struct {
	calls int
	fn    func(n int) (llm.Response, error)
}

func (c *completer) Complete(_ context.Context, _ llm.Request) (llm.Response, error) {
	c.calls++
	return c.fn(c.calls)
}

func says(text string) *completer {
	return &completer{fn: func(int) (llm.Response, error) {
		return llm.Response{Text: text, Provider: "groq", Model: "m", Tier: llm.Free}, nil
	}}
}

type env struct {
	blobs *blob.Memory
	run   *visiontest.Runner
	llm   *completer
	p     *Pipeline
	now   time.Time
}

func photoBytes(natural bool) []byte {
	img := capturetest.Scene(1, 800, 600)
	var buf bytes.Buffer
	if natural {
		_ = jpeg.Encode(&buf, img, nil)
	} else {
		_ = jpeg.Encode(&buf, capturetest.ScreenRecapture(img, 4.3, 0.12), nil)
	}
	return buf.Bytes()
}

func newEnv(t *testing.T, natural bool, r *visiontest.Runner, c *completer) *env {
	t.Helper()
	e := &env{blobs: blob.NewMemory(), run: r, llm: c, now: t0}
	_ = e.blobs.Put(context.Background(), "k.jpg", "image/jpeg", photoBytes(natural))
	var rn vision.Runner
	var names []string
	if r != nil {
		rn, names = r, vision.COCONames
	}
	e.p = &Pipeline{Blobs: e.blobs, Runner: rn, Enricher: c, ClassNames: names, Log: quiet, Now: func() time.Time { return e.now }}
	return e
}

func (e *env) run1(attempts int) (Outcome, error) {
	return e.p.Run(context.Background(), Input{CaptureID: "c", ImageKey: "k.jpg", Attempts: attempts})
}

func hasReason(o Outcome, r string) bool {
	for _, x := range o.Reasons {
		if x == r {
			return true
		}
	}
	return false
}

func TestCleanCaptureIsVerifiedWithFullProofChain(t *testing.T) {
	e := newEnv(t, true, &visiontest.Runner{Moire: []float32{0.1}, Boxes: []visiontest.Box{{Class: "tv", Score: 0.9}}}, says(llmJSON("Electronics", "TVs", 0.92)))
	o, err := e.run1(0)
	if err != nil || o.Status != StatusVerified || len(o.Reasons) != 0 || o.Enrichment == nil || o.Enrichment.Category != "Electronics" {
		t.Fatalf("%v %+v", err, o)
	}
	for _, k := range []string{"moire", "yolo", "consistency", "vision_response", "decision", "timings_ms"} {
		if _, ok := o.Verification[k]; !ok {
			t.Errorf("verification missing %q", k)
		}
	}
	if e.llm.calls != 1 {
		t.Fatalf("llm calls = %d", e.llm.calls)
	}
}

func TestConfidentScreenRejectionSpendsNothingOnTheLLM(t *testing.T) {
	e := newEnv(t, false, &visiontest.Runner{Moire: []float32{0.85}, Boxes: []visiontest.Box{{Class: "tv", Score: 0.9}}}, says(llmJSON("Electronics", "TVs", 0.9)))
	o, _ := e.run1(0)
	if o.Status != StatusRejected || !hasReason(o, ReasonScreenRecapture) {
		t.Fatalf("%+v", o)
	}
	if e.llm.calls != 0 || func() bool { _, y := e.run.Calls(); return y != 0 }() {
		t.Fatalf("a rejected capture must not cost anything further: llm=%d", e.llm.calls)
	}
	if o.Enrichment != nil {
		t.Fatal("rejected capture carries enrichment")
	}
}

func TestMidScoreAndHeuristicOnlySendToReviewNeverReject(t *testing.T) {
	// model between 0.5 and 0.7 -> review, and the pipeline continues to enrich
	e := newEnv(t, true, &visiontest.Runner{Moire: []float32{0.6}, Boxes: []visiontest.Box{{Class: "tv", Score: 0.9}}}, says(llmJSON("Electronics", "TVs", 0.9)))
	o, _ := e.run1(0)
	if o.Status != StatusReview || !hasReason(o, ReasonPossibleScreen) || e.llm.calls != 1 {
		t.Fatalf("%+v calls=%d", o, e.llm.calls)
	}
	// no models at all: a screen-looking photo is caught by the heuristic, but only for review
	h := newEnv(t, false, nil, says(llmJSON("Electronics", "TVs", 0.9)))
	o, _ = h.run1(0)
	if o.Status != StatusReview || !hasReason(o, ReasonPossibleScreen) {
		t.Fatalf("heuristic-only: %+v", o)
	}
	if o.Status == StatusRejected {
		t.Fatal("the heuristic must never reject")
	}
}

func TestMissingModelsAreSkippedNotBlocking(t *testing.T) {
	e := newEnv(t, true, &visiontest.Runner{MoireErr: vision.ErrModelMissing, YoloErr: vision.ErrModelMissing}, says(llmJSON("Electronics", "TVs", 0.9)))
	o, err := e.run1(0)
	if err != nil || o.Status != StatusVerified {
		t.Fatalf("spec fallback: missing models must not block publication: %v %+v", err, o)
	}
	if m := o.Verification["moire"].(map[string]any)["model"].(map[string]any)["status"]; m != "skipped" {
		t.Fatalf("moire model status %v", m)
	}
	if y := o.Verification["yolo"].(map[string]any)["status"]; y != "skipped" {
		t.Fatalf("yolo status %v", y)
	}
	if _, ok := o.Verification["consistency"]; ok {
		t.Fatal("consistency cannot run without detections")
	}
}

func TestConsistencyAndConfidenceRouting(t *testing.T) {
	cases := []struct {
		name   string
		boxes  []visiontest.Box
		llm    string
		status string
		reason string
	}{
		{"category mismatch", []visiontest.Box{{Class: "couch", Score: 0.9}}, llmJSON("Electronics", "TVs", 0.9), StatusReview, ReasonCategoryMismatch},
		{"nothing detected", nil, llmJSON("Electronics", "TVs", 0.9), StatusReview, ReasonNoObject},
		{"only a person", []visiontest.Box{{Class: "person", Score: 0.95}}, llmJSON("Fashion", "Men", 0.9), StatusReview, ReasonNoObject},
		{"weak detection", []visiontest.Box{{Class: "tv", Score: 0.4}}, llmJSON("Electronics", "TVs", 0.9), StatusReview, ReasonInconclusive},
		{"low llm confidence", []visiontest.Box{{Class: "tv", Score: 0.9}}, llmJSON("Electronics", "TVs", 0.59), StatusReview, ReasonLowConfidence},
		{"exactly at threshold publishes", []visiontest.Box{{Class: "tv", Score: 0.9}}, llmJSON("Electronics", "TVs", 0.6), StatusVerified, ""},
	}
	for _, c := range cases {
		e := newEnv(t, true, &visiontest.Runner{Moire: []float32{0.05}, Boxes: c.boxes}, says(c.llm))
		o, err := e.run1(0)
		if err != nil || o.Status != c.status || (c.reason != "" && !hasReason(o, c.reason)) {
			t.Errorf("%s: %v status=%s reasons=%v", c.name, err, o.Status, o.Reasons)
		}
	}
	// reasons accumulate: possible screen AND mismatch AND low confidence
	e := newEnv(t, true, &visiontest.Runner{Moire: []float32{0.6}, Boxes: []visiontest.Box{{Class: "couch", Score: 0.9}}}, says(llmJSON("Electronics", "TVs", 0.3)))
	o, _ := e.run1(0)
	if len(o.Reasons) != 3 {
		t.Fatalf("reasons: %v", o.Reasons)
	}
}

func TestUnparseableOutputIsFlaggedAfterOneRetry(t *testing.T) {
	e := newEnv(t, true, nil, says("I cannot help with that"))
	o, err := e.run1(0)
	if err != nil || o.Status != StatusReview || !hasReason(o, ReasonUnparseable) || e.llm.calls != 2 {
		t.Fatalf("%v %+v calls=%d", err, o, e.llm.calls)
	}
}

func TestProviderOutageSchedulesRetriesThenGivesUpAfterOneHour(t *testing.T) {
	down := &completer{fn: func(int) (llm.Response, error) {
		return llm.Response{}, &llm.ChainError{Transient: true, Attempts: []llm.Attempt{{Provider: "x", Err: "503"}}}
	}}
	e := newEnv(t, true, nil, down)
	o, err := e.run1(0)
	if err != nil || o.Status != StatusPending || o.Attempts != 1 || o.NextRetryAt == nil || !o.NextRetryAt.Equal(t0.Add(5*time.Minute)) || !hasReason(o, ReasonProvidersDown) {
		t.Fatalf("first failure: %v %+v", err, o)
	}
	o, _ = e.run1(10)
	if o.Status != StatusPending || o.Attempts != 11 {
		t.Fatalf("11th failure still retries: %+v", o)
	}
	o, _ = e.run1(11) // the 12th failure = 1 hour of 5-minute retries
	if o.Status != StatusFailed || o.NextRetryAt != nil || o.Attempts != 12 {
		t.Fatalf("after an hour: %+v", o)
	}
}

func TestPermanentRefusalFailsImmediately(t *testing.T) {
	refuse := &completer{fn: func(int) (llm.Response, error) {
		return llm.Response{}, &llm.ChainError{Transient: false, Attempts: []llm.Attempt{{Provider: "x", Err: "400"}}}
	}}
	o, err := newEnv(t, true, nil, refuse).run1(0)
	if err != nil || o.Status != StatusFailed || !hasReason(o, ReasonProvidersRefused) || o.NextRetryAt != nil {
		t.Fatalf("%v %+v", err, o)
	}
}

func TestRunnerOutageIsPendingNotFailOpen(t *testing.T) {
	e := newEnv(t, false, &visiontest.Runner{MoireErr: errors.New("connection refused")}, says(llmJSON("Electronics", "TVs", 0.9)))
	o, err := e.run1(0)
	if err != nil || o.Status != StatusPending || !hasReason(o, ReasonRunnerDown) || e.llm.calls != 0 {
		t.Fatalf("a model-runner outage must not let unchecked images through: %v %+v calls=%d", err, o, e.llm.calls)
	}
	y := newEnv(t, true, &visiontest.Runner{Moire: []float32{0.1}, YoloErr: errors.New("timeout")}, says(llmJSON("Electronics", "TVs", 0.9)))
	if o, _ := y.run1(0); o.Status != StatusPending || y.llm.calls != 0 {
		t.Fatalf("detector outage: %+v", o)
	}
}

func TestStorageFailuresAreClassified(t *testing.T) {
	e := newEnv(t, true, nil, says(llmJSON("Electronics", "TVs", 0.9)))
	_, err := e.p.Run(context.Background(), Input{ImageKey: "missing.jpg"})
	if !bus.IsPermanent(err) {
		t.Fatalf("missing image must be permanent (park it): %v", err)
	}
	_ = e.blobs.Put(context.Background(), "junk.jpg", "image/jpeg", []byte("not a jpeg"))
	if _, err := e.p.Run(context.Background(), Input{ImageKey: "junk.jpg"}); !bus.IsPermanent(err) {
		t.Fatalf("corrupt image must be permanent: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	slow := &completer{fn: func(int) (llm.Response, error) { return llm.Response{}, ctx.Err() }}
	if _, err := newEnv(t, true, nil, slow).p.Run(ctx, Input{ImageKey: "k.jpg"}); err == nil || strings.Contains(err.Error(), "pending") {
		t.Fatalf("cancelled context must surface as an error, not a verdict: %v", err)
	}
}
