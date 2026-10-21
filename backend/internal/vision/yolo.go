package vision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"math"
	"sort"

	"github.com/dericbi/sokofiti/backend/internal/imaging"
)

const (
	YOLOSize      = 640
	yoloConf      = 0.25
	yoloIoU       = 0.45
	maxDetections = 10
)

// Detection is one detected object. Box is normalised to the original image (x1,y1,x2,y2).
type Detection struct {
	Class      string     `json:"class"`
	Category   string     `json:"category,omitempty"` // SokoFiti category this class maps to; empty for non-products
	Confidence float64    `json:"confidence"`
	Box        [4]float64 `json:"box"`
}

// Letterbox scales img to fit size x size keeping aspect ratio, padding with grey (114), and
// returns the NCHW tensor plus the scale and padding needed to map boxes back.
func Letterbox(img image.Image, size int) (data []float32, scale, padX, padY float64) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	scale = math.Min(float64(size)/float64(w), float64(size)/float64(h))
	nw, nh := max(int(math.Round(float64(w)*scale)), 1), max(int(math.Round(float64(h)*scale)), 1)
	small := imaging.Resize(img, nw, nh)
	canvas := image.NewRGBA(image.Rect(0, 0, size, size))
	for i := 0; i < len(canvas.Pix); i += 4 {
		canvas.Pix[i], canvas.Pix[i+1], canvas.Pix[i+2], canvas.Pix[i+3] = 114, 114, 114, 255
	}
	padX, padY = float64(size-nw)/2, float64(size-nh)/2
	ox, oy := int(padX), int(padY)
	for y := 0; y < nh; y++ {
		copy(canvas.Pix[((y+oy)*size+ox)*4:], small.Pix[y*nw*4:(y+1)*nw*4])
	}
	return ToTensor(canvas, size, size, [3]float32{}, [3]float32{1, 1, 1}), scale, padX, padY
}

// DecodeYOLO decodes a YOLOv8-style output of shape [1, 4+nc, anchors]: rows 0-3 are cx,cy,w,h in
// letterboxed pixels, rows 4.. are per-class scores. It applies a confidence threshold and
// class-wise non-maximum suppression, and returns at most 10 detections by confidence.
func DecodeYOLO(out []float32, shape []int, names []string, scale, padX, padY float64, imgW, imgH int) ([]Detection, error) {
	if len(shape) != 3 || shape[0] != 1 || shape[1] != 4+len(names) || len(out) != shape[1]*shape[2] {
		return nil, fmt.Errorf("yolo output shape %v does not match %d classes", shape, len(names))
	}
	A, nc := shape[2], len(names)
	var cands []Detection
	for i := 0; i < A; i++ {
		best, cls := float32(0), -1
		for c := 0; c < nc; c++ {
			if s := out[(4+c)*A+i]; s > best {
				best, cls = s, c
			}
		}
		if cls < 0 || float64(best) < yoloConf {
			continue
		}
		cx, cy, w, h := float64(out[i]), float64(out[A+i]), float64(out[2*A+i]), float64(out[3*A+i])
		x1, y1 := ((cx-w/2)-padX)/scale/float64(imgW), ((cy-h/2)-padY)/scale/float64(imgH)
		x2, y2 := ((cx+w/2)-padX)/scale/float64(imgW), ((cy+h/2)-padY)/scale/float64(imgH)
		cands = append(cands, Detection{Class: names[cls], Confidence: float64(best),
			Box: [4]float64{clamp01(x1), clamp01(y1), clamp01(x2), clamp01(y2)}})
	}
	sort.Slice(cands, func(a, b int) bool { return cands[a].Confidence > cands[b].Confidence })
	var kept []Detection
	for _, c := range cands {
		dup := false
		for _, k := range kept {
			if k.Class == c.Class && iou(k.Box, c.Box) > yoloIoU {
				dup = true
				break
			}
		}
		if !dup {
			kept = append(kept, c)
			if len(kept) == maxDetections {
				break
			}
		}
	}
	for i := range kept {
		kept[i].Category = CategoryOf(kept[i].Class)
	}
	return kept, nil
}

func iou(a, b [4]float64) float64 {
	ix := math.Max(0, math.Min(a[2], b[2])-math.Max(a[0], b[0]))
	iy := math.Max(0, math.Min(a[3], b[3])-math.Max(a[1], b[1]))
	inter := ix * iy
	union := (a[2]-a[0])*(a[3]-a[1]) + (b[2]-b[0])*(b[3]-b[1]) - inter
	if union <= 0 {
		return 0
	}
	return inter / union
}

// Detect runs the object detector. It returns ErrModelMissing when no weights are deployed.
func Detect(ctx context.Context, r Runner, img image.Image, names []string) ([]Detection, error) {
	b := img.Bounds()
	data, scale, px, py := Letterbox(img, YOLOSize)
	out, shape, err := r.Run(ctx, "yolo", []int{1, 3, YOLOSize, YOLOSize}, data)
	if err != nil {
		return nil, err
	}
	return DecodeYOLO(out, shape, names, scale, px, py, b.Dx(), b.Dy())
}

// DetectionsJSON renders detections for the LLM prompt: classes and confidences only.
func DetectionsJSON(d []Detection) string {
	type item struct {
		Class      string  `json:"class"`
		Confidence float64 `json:"confidence"`
	}
	items := make([]item, 0, len(d))
	for _, x := range d {
		items = append(items, item{x.Class, math.Round(x.Confidence*100) / 100})
	}
	b, _ := json.Marshal(items)
	return string(b)
}

// Consistency is the outcome of comparing what the detector sees with the declared category.
type Consistency struct {
	Result string  `json:"result"` // pass | category_mismatch | no_object_detected | object_inconclusive
	Top    string  `json:"top_class,omitempty"`
	TopCat string  `json:"top_category,omitempty"`
	Conf   float64 `json:"top_confidence,omitempty"`
}

// Thresholds from spec 1.3.
const (
	matchConf    = 0.6
	mismatchConf = 0.8
)

// CheckConsistency applies the spec's category-match rules to the best product detection
// (people are never products). Anything other than "pass" sends the listing to review.
func CheckConsistency(dets []Detection, declaredCategory string) Consistency {
	var top *Detection
	for i := range dets {
		if dets[i].Class != "person" && (top == nil || dets[i].Confidence > top.Confidence) {
			top = &dets[i]
		}
	}
	if top == nil {
		return Consistency{Result: "no_object_detected"}
	}
	c := Consistency{Top: top.Class, TopCat: top.Category, Conf: top.Confidence}
	switch {
	case top.Category == declaredCategory && top.Confidence > matchConf:
		c.Result = "pass"
	case top.Category != declaredCategory && top.Confidence > mismatchConf:
		c.Result = "category_mismatch"
	default:
		c.Result = "object_inconclusive"
	}
	return c
}

var errNoNames = errors.New("no class names")

// LoadClassNames validates a class-name list for a fine-tuned model (JSON array of strings).
func LoadClassNames(raw []byte) ([]string, error) {
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil || len(names) == 0 {
		return nil, errNoNames
	}
	return names, nil
}
