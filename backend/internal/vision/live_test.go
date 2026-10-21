package vision

import (
	"context"
	"math"
	"os"
	"testing"

	"github.com/dericbi/sokofiti/backend/internal/capture/capturetest"
)

// Runs against a real tools/modelrunner started with the synthetic models from make_test_models.py:
//
//	python3 tools/modelrunner/make_test_models.py /tmp/models
//	MODELS_DIR=/tmp/models PORT=18090 python3 tools/modelrunner/server.py &
//	TEST_RUNNER_URL=http://127.0.0.1:18090 go test ./internal/vision -run Live
func liveRunner(t *testing.T) *HTTPRunner {
	url := os.Getenv("TEST_RUNNER_URL")
	if url == "" {
		t.Skip("TEST_RUNNER_URL not set")
	}
	return &HTTPRunner{BaseURL: url}
}

func TestLiveRunnerMoireNumbersMatchSigmoid(t *testing.T) {
	r := liveRunner(t)
	for _, v := range []float32{0, 2, -3} {
		data := make([]float32, 3*224*224)
		for i := range data {
			data[i] = v
		}
		out, shape, err := r.Run(context.Background(), "moire", []int{1, 3, 224, 224}, data)
		want := 1 / (1 + math.Exp(-float64(v)))
		if err != nil || len(out) != 1 || math.Abs(float64(out[0])-want) > 1e-5 || len(shape) != 2 {
			t.Fatalf("v=%v: out=%v shape=%v err=%v want=%v", v, out, shape, err, want)
		}
	}
	if _, _, err := r.Run(context.Background(), "moire", []int{1, 3, 100, 100}, make([]float32, 3*100*100)); err == nil {
		t.Fatal("wrong input shape accepted by the live runner")
	}
}

func TestLiveDetectDecodesPlantedBoxThroughRealONNX(t *testing.T) {
	r := liveRunner(t)
	img := capturetest.Scene(1, 400, 200)
	dets, err := Detect(context.Background(), r, img, COCONames)
	if err != nil || len(dets) != 1 {
		t.Fatalf("%v %v", err, dets)
	}
	d := dets[0]
	want := [4]float64{0.25, 0.25, 0.75, 0.75}
	for i := range want {
		if math.Abs(d.Box[i]-want[i]) > 1e-3 {
			t.Fatalf("box %v want %v", d.Box, want)
		}
	}
	if d.Class != "tv" || d.Category != "Electronics" || math.Abs(d.Confidence-0.91) > 1e-5 {
		t.Fatalf("%+v", d)
	}
	if c := CheckConsistency(dets, "Electronics"); c.Result != "pass" {
		t.Fatalf("consistency: %+v", c)
	}
	if score, err := ModelMoire(context.Background(), r, img); err != nil || score < 0 || score > 1 {
		t.Fatalf("ModelMoire: %v %v", score, err)
	}
}

func TestLiveMissingModelSurfacesAsErrModelMissing(t *testing.T) {
	url := os.Getenv("TEST_RUNNER_URL_NO_YOLO")
	if url == "" {
		t.Skip("TEST_RUNNER_URL_NO_YOLO not set")
	}
	_, err := Detect(context.Background(), &HTTPRunner{BaseURL: url}, capturetest.Scene(1, 300, 200), COCONames)
	if err != ErrModelMissing {
		t.Fatalf("got %v, want ErrModelMissing", err)
	}
}
