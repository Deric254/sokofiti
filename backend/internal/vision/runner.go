package vision

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrModelMissing means the runner has no weights for this model. The spec allows running
	// without it (the check is skipped, never blocking an upload) until the model is deployed.
	ErrModelMissing = errors.New("model not available")
	errBadOutput    = errors.New("unexpected model output")
)

// Runner executes an ONNX model on float32 tensors.
type Runner interface {
	Run(ctx context.Context, model string, shape []int, data []float32) (out []float32, outShape []int, err error)
}

// HTTPRunner talks to the model-runner service (tools/modelrunner): POST /v1/run/{model} with the
// tensor as raw little-endian float32 and its shape in the X-Shape header.
type HTTPRunner struct {
	BaseURL string
	Client  *http.Client
}

func (r *HTTPRunner) Run(ctx context.Context, model string, shape []int, data []float32) ([]float32, []int, error) {
	buf := make([]byte, 4*len(data))
	for i, v := range data {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(r.BaseURL, "/")+"/v1/run/"+model, bytes.NewReader(buf))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("X-Shape", joinInts(shape))
	req.Header.Set("Content-Type", "application/octet-stream")
	c := r.Client
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("model runner: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, nil, fmt.Errorf("model runner: %w", err)
	}
	switch {
	case resp.StatusCode == http.StatusServiceUnavailable && strings.Contains(string(body), "model_missing"):
		return nil, nil, ErrModelMissing
	case resp.StatusCode != http.StatusOK:
		return nil, nil, fmt.Errorf("model runner: status %d", resp.StatusCode)
	case len(body)%4 != 0:
		return nil, nil, errBadOutput
	}
	outShape, err := splitInts(resp.Header.Get("X-Shape"))
	if err != nil {
		return nil, nil, errBadOutput
	}
	out := make([]float32, len(body)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(body[i*4:]))
	}
	return out, outShape, nil
}

func joinInts(a []int) string {
	s := make([]string, len(a))
	for i, v := range a {
		s[i] = strconv.Itoa(v)
	}
	return strings.Join(s, ",")
}

func splitInts(s string) ([]int, error) {
	var out []int
	for _, p := range strings.Split(s, ",") {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || v < 0 {
			return nil, errBadOutput
		}
		out = append(out, v)
	}
	return out, nil
}

// ToTensor converts an RGBA image to a [1,3,h,w] float32 tensor: (pixel/255 - mean) / std.
func ToTensor(img *image.RGBA, w, h int, mean, std [3]float32) []float32 {
	out := make([]float32, 3*w*h)
	plane := w * h
	for i := 0; i < plane; i++ {
		for c := 0; c < 3; c++ {
			out[c*plane+i] = (float32(img.Pix[i*4+c])/255 - mean[c]) / std[c]
		}
	}
	return out
}
