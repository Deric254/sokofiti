// Package visiontest provides a scriptable fake model runner for tests.
package visiontest

import (
	"context"
	"errors"
	"sync"

	"github.com/dericbi/sokofiti/backend/internal/vision"
)

// Box plants one detection of a COCO class with the given confidence.
type Box struct {
	Class string
	Score float32
}

// Runner answers "moire" and "yolo" requests from its fields. Fields may be changed between calls.
type Runner struct {
	mu       sync.Mutex
	Moire    []float32
	MoireErr error
	Boxes    []Box
	YoloErr  error

	moireCalls, yoloCalls int
}

func (r *Runner) Calls() (moire, yolo int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.moireCalls, r.yoloCalls
}

func (r *Runner) Set(f func(*Runner)) { r.mu.Lock(); f(r); r.mu.Unlock() }

func (r *Runner) Run(_ context.Context, model string, _ []int, _ []float32) ([]float32, []int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch model {
	case "moire":
		r.moireCalls++
		return r.Moire, nil, r.MoireErr
	case "yolo":
		r.yoloCalls++
		if r.YoloErr != nil {
			return nil, nil, r.YoloErr
		}
		const anchors = 50
		out := make([]float32, (4+len(vision.COCONames))*anchors)
		for i, b := range r.Boxes {
			for ci, n := range vision.COCONames {
				if n == b.Class {
					out[i], out[anchors+i], out[2*anchors+i], out[3*anchors+i] = 320, 320, 200+float32(i*30), 200+float32(i*30)
					out[(4+ci)*anchors+i] = b.Score
				}
			}
		}
		return out, []int{1, 4 + len(vision.COCONames), anchors}, nil
	}
	return nil, nil, errors.New("unknown model " + model)
}
