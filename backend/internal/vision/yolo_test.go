package vision

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dericbi/sokofiti/backend/internal/capture/capturetest"
)

// plant builds a [1, 4+nc, A] YOLO output with the given detections: {anchor, cx, cy, w, h, class, score}.
type plantedBox struct {
	anchor       int
	cx, cy, w, h float32
	class        int
	score        float32
}

func plant(nc, anchors int, boxes ...plantedBox) ([]float32, []int) {
	out := make([]float32, (4+nc)*anchors)
	for _, b := range boxes {
		out[b.anchor], out[anchors+b.anchor], out[2*anchors+b.anchor], out[3*anchors+b.anchor] = b.cx, b.cy, b.w, b.h
		out[(4+b.class)*anchors+b.anchor] = b.score
	}
	return out, []int{1, 4 + nc, anchors}
}

func idx(name string) int {
	for i, n := range COCONames {
		if n == name {
			return i
		}
	}
	panic(name)
}

func TestCOCOTableIsComplete(t *testing.T) {
	if len(COCONames) != 80 || COCONames[0] != "person" || COCONames[79] != "toothbrush" || COCONames[idx("tv")] != "tv" {
		t.Fatalf("COCO table malformed: %d entries", len(COCONames))
	}
	for _, n := range COCONames {
		if c := CategoryOf(n); n == "person" && c != "" || n != "person" && !categories[c] {
			t.Errorf("%s maps to invalid category %q", n, c)
		}
	}
	if CategoryOf("tv") != "Electronics" || CategoryOf("couch") != "Home" || CategoryOf("cow") != "Agriculture" ||
		CategoryOf("toothbrush") != "Other" || CategoryOf("Fashion") != "Fashion" || CategoryOf("person") != "" {
		t.Fatal("category mapping wrong")
	}
}

func TestLetterboxGeometry(t *testing.T) {
	img := capturetest.Scene(1, 400, 200) // 2:1
	data, scale, padX, padY := Letterbox(img, 640)
	if scale != 1.6 || padX != 0 || padY != 160 || len(data) != 3*640*640 {
		t.Fatalf("scale=%v pad=(%v,%v) n=%d", scale, padX, padY, len(data))
	}
	plane := 640 * 640
	const grey = float32(114) / 255 // the standard YOLO padding colour, normalised to 0..1
	if g := data[0*plane+5*640+5]; g != grey || data[1*plane+5*640+5] != grey || data[2*plane+5*640+5] != grey {
		t.Fatalf("padding value %v, want %v", g, grey)
	}
	if data[0*plane+320*640+320] == grey && data[1*plane+320*640+320] == grey && data[2*plane+320*640+320] == grey {
		t.Fatal("image area was not drawn")
	}
}

func TestDecodeYOLOMapsBoxesBackToTheOriginalImage(t *testing.T) {
	// original 400x200 -> scale 1.6, padY 160. A box centred at letterbox (320,320) of 320x160 px
	// is original x:100..300, y:50..150 => normalised 0.25..0.75, 0.25..0.75.
	out, shape := plant(80, 8400, plantedBox{anchor: 7, cx: 320, cy: 320, w: 320, h: 160, class: idx("tv"), score: 0.91})
	dets, err := DecodeYOLO(out, shape, COCONames, 1.6, 0, 160, 400, 200)
	if err != nil || len(dets) != 1 {
		t.Fatalf("%v %v", err, dets)
	}
	d := dets[0]
	want := [4]float64{0.25, 0.25, 0.75, 0.75}
	for i := range want {
		if math.Abs(d.Box[i]-want[i]) > 1e-4 {
			t.Fatalf("box %v want %v", d.Box, want)
		}
	}
	if d.Class != "tv" || d.Category != "Electronics" || math.Abs(d.Confidence-0.91) > 1e-6 {
		t.Fatalf("%+v", d)
	}
}

func TestDecodeYOLOThresholdNMSAndLimits(t *testing.T) {
	boxes := []plantedBox{
		{0, 300, 300, 200, 200, idx("tv"), 0.9},
		{1, 305, 302, 198, 202, idx("tv"), 0.8},       // near-duplicate of the first: suppressed
		{2, 300, 300, 200, 200, idx("laptop"), 0.7},   // same place, different class: kept
		{3, 100, 100, 50, 50, idx("cell phone"), 0.2}, // below the 0.25 threshold
		{4, 500, 500, 60, 60, idx("tv"), 0.5},         // same class, far away: kept
	}
	out, shape := plant(80, 100, boxes...)
	dets, err := DecodeYOLO(out, shape, COCONames, 1, 0, 0, 640, 640)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range dets {
		got = append(got, d.Class)
	}
	if len(dets) != 3 || got[0] != "tv" || got[1] != "laptop" || got[2] != "tv" {
		t.Fatalf("got %v", got)
	}
	// more than 10 distinct objects: capped, highest confidence first
	var many []plantedBox
	for i := 0; i < 15; i++ {
		many = append(many, plantedBox{i, float32(40 * (i + 1)), 50, 20, 20, idx("bottle"), 0.5 + float32(i)/100})
	}
	out, shape = plant(80, 100, many...)
	dets, _ = DecodeYOLO(out, shape, COCONames, 1, 0, 0, 640, 640)
	if len(dets) != 10 || dets[0].Confidence < dets[9].Confidence {
		t.Fatalf("limit/order: %d", len(dets))
	}
}

func TestDecodeYOLORejectsMismatchedOutput(t *testing.T) {
	out, shape := plant(80, 100)
	for name, sh := range map[string][]int{"wrong classes": {1, 4 + 10, 100}, "batch 2": {2, 84, 100}, "rank 2": {84, 100}, "wrong size": {1, 84, 99}} {
		if _, err := DecodeYOLO(out, sh, COCONames, 1, 0, 0, 640, 640); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	_ = shape
}

func TestCheckConsistencyFollowsSpecRules(t *testing.T) {
	det := func(class string, conf float64) []Detection {
		return []Detection{{Class: class, Category: CategoryOf(class), Confidence: conf}}
	}
	cases := []struct {
		name     string
		dets     []Detection
		declared string
		want     string
	}{
		{"match above 0.6", det("tv", 0.61), "Electronics", "pass"},
		{"match exactly 0.6 is not enough", det("tv", 0.6), "Electronics", "object_inconclusive"},
		{"different category above 0.8", det("couch", 0.81), "Electronics", "category_mismatch"},
		{"different category at 0.8 is inconclusive", det("couch", 0.8), "Electronics", "object_inconclusive"},
		{"different category, weak", det("couch", 0.4), "Electronics", "object_inconclusive"},
		{"nothing detected", nil, "Electronics", "no_object_detected"},
		{"only a person", det("person", 0.99), "Fashion", "no_object_detected"},
		{"person ignored, product used", append(det("person", 0.99), det("tv", 0.9)...), "Electronics", "pass"},
		{"best of several wins", append(det("couch", 0.7), det("tv", 0.95)...), "Electronics", "pass"},
		{"unmapped class is Other", det("book", 0.9), "Other", "pass"},
	}
	for _, c := range cases {
		if got := CheckConsistency(c.dets, c.declared); got.Result != c.want {
			t.Errorf("%s: got %s want %s", c.name, got.Result, c.want)
		}
	}
}

func TestDetectionsJSONIsCompactAndLeaksNoGeometry(t *testing.T) {
	s := DetectionsJSON([]Detection{{Class: "tv", Confidence: 0.91234, Box: [4]float64{0.1, 0.2, 0.3, 0.4}}})
	if s != `[{"class":"tv","confidence":0.91}]` {
		t.Fatal(s)
	}
	if DetectionsJSON(nil) != "[]" {
		t.Fatal("empty detections must render as []")
	}
}

func TestHTTPRunnerWireFormat(t *testing.T) {
	var gotShape, gotPath string
	var gotN int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotShape, gotPath = r.Header.Get("X-Shape"), r.URL.Path
		body, _ := io.ReadAll(r.Body)
		gotN = len(body) / 4
		if gotN > 0 && math.Float32frombits(binary.LittleEndian.Uint32(body)) != 1.5 {
			t.Error("tensor not little-endian float32")
		}
		switch r.URL.Path {
		case "/v1/run/gone":
			w.WriteHeader(503)
			_, _ = w.Write([]byte(`{"error":"model_missing"}`))
		case "/v1/run/broken":
			w.WriteHeader(500)
		default:
			w.Header().Set("X-Shape", "1,2")
			b := make([]byte, 8)
			binary.LittleEndian.PutUint32(b, math.Float32bits(0.25))
			binary.LittleEndian.PutUint32(b[4:], math.Float32bits(-3))
			_, _ = w.Write(b)
		}
	}))
	defer srv.Close()
	r := &HTTPRunner{BaseURL: srv.URL + "/"}
	in := make([]float32, 12)
	in[0] = 1.5
	out, shape, err := r.Run(context.Background(), "moire", []int{1, 3, 2, 2}, in)
	if err != nil || len(out) != 2 || out[0] != 0.25 || out[1] != -3 || len(shape) != 2 || shape[1] != 2 {
		t.Fatalf("%v %v %v", out, shape, err)
	}
	if gotPath != "/v1/run/moire" || gotShape != "1,3,2,2" || gotN != 12 {
		t.Fatalf("path=%s shape=%s n=%d", gotPath, gotShape, gotN)
	}
	if _, _, err := r.Run(context.Background(), "gone", []int{1}, []float32{1.5}); err != ErrModelMissing {
		t.Fatalf("missing model: %v", err)
	}
	if _, _, err := r.Run(context.Background(), "broken", []int{1}, []float32{1.5}); err == nil || err == ErrModelMissing {
		t.Fatalf("500 must be a plain error: %v", err)
	}
	if _, _, err := (&HTTPRunner{BaseURL: "http://127.0.0.1:1"}).Run(context.Background(), "x", []int{1}, []float32{1}); err == nil {
		t.Fatal("unreachable runner accepted")
	}
}
