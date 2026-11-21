package indexer

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/dericbi/sokofiti/backend/internal/embed"
	"github.com/dericbi/sokofiti/backend/internal/store"
)

type memState struct {
	mu     sync.Mutex
	due    []store.EmbedJob
	stored map[string]string // id -> md5
	stale  map[string]bool   // ids whose text changed meanwhile
}

func (m *memState) EmbeddingsDue(_ context.Context, _ string, limit int) ([]store.EmbedJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.EmbedJob
	for _, j := range m.due {
		if _, done := m.stored[j.ID]; !done && len(out) < limit {
			out = append(out, j)
		}
	}
	return out, nil
}

func (m *memState) SetEmbedding(_ context.Context, id, _, _, md5hex string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stale[id] {
		return false, nil
	}
	m.stored[id] = md5hex
	return true, nil
}

type fakeEmbedder struct {
	poison string
	down   bool
	calls  int
}

func (f *fakeEmbedder) Model() string { return embed.Model }
func (f *fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	f.calls++
	if f.down {
		return nil, errors.New("provider down")
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		if f.poison != "" && strings.Contains(t, f.poison) {
			return nil, errors.New("rejected text")
		}
		out[i] = make([]float32, embed.Dim)
		out[i][0] = 1
	}
	return out, nil
}

func svc(st State, e embed.Embedder, batch int) *Service {
	return &Service{State: st, Embedder: e, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Batch: batch}
}

func jobs(texts ...string) []store.EmbedJob {
	out := make([]store.EmbedJob, len(texts))
	for i, t := range texts {
		out[i] = store.EmbedJob{ID: string(rune('a' + i)), Text: t}
	}
	return out
}

func TestTextIsTitleSpaceDescription(t *testing.T) {
	if Text("Sofa", "Three seater") != "Sofa Three seater" || Text("Sofa", "") != "Sofa " {
		t.Fatal("must match the SQL expression title || ' ' || description exactly")
	}
}

func TestRunOnceEmbedsEverythingDueInBatches(t *testing.T) {
	m := &memState{due: jobs("a1 x", "b2 x", "c3 x", "d4 x", "e5 x"), stored: map[string]string{}}
	e := &fakeEmbedder{}
	n, err := svc(m, e, 2).RunOnce(context.Background())
	if err != nil || n != 5 || len(m.stored) != 5 || e.calls != 3 {
		t.Fatalf("n=%d err=%v stored=%d calls=%d", n, err, len(m.stored), e.calls)
	}
	if m.stored["a"] != sum("a1 x") {
		t.Fatal("md5 must be of the exact embedded text")
	}
	if n, _ := svc(m, e, 2).RunOnce(context.Background()); n != 0 {
		t.Fatal("nothing should be due the second time")
	}
}

func TestOnePoisonedListingDoesNotBlockTheRest(t *testing.T) {
	m := &memState{due: jobs("fine one", "POISON", "fine two"), stored: map[string]string{}}
	n, err := svc(m, &fakeEmbedder{poison: "POISON"}, 8).RunOnce(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if _, bad := m.stored["b"]; bad || len(m.stored) != 2 {
		t.Fatalf("stored %v", m.stored)
	}
}

func TestAnOutageIsReportedAndStopsThePass(t *testing.T) {
	m := &memState{due: jobs("x", "y"), stored: map[string]string{}}
	n, err := svc(m, &fakeEmbedder{down: true}, 8).RunOnce(context.Background())
	if err == nil || n != 0 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func TestStaleVectorsAreNotCountedAndDoNotSpin(t *testing.T) {
	m := &memState{due: jobs("x", "y"), stored: map[string]string{}, stale: map[string]bool{"a": true, "b": true}}
	e := &fakeEmbedder{}
	n, err := svc(m, e, 8).RunOnce(context.Background())
	if err != nil || n != 0 || e.calls != 1 {
		t.Fatalf("n=%d err=%v calls=%d", n, err, e.calls)
	}
}

func TestCancelledContextStopsIndexing(t *testing.T) {
	m := &memState{due: jobs("x", "POISON"), stored: map[string]string{}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e := &cancelEmbedder{}
	if _, err := svc(m, e, 8).RunOnce(ctx); err == nil || e.calls != 1 {
		t.Fatalf("err=%v calls=%d: a cancelled pass must not retry item by item", err, e.calls)
	}
}

type cancelEmbedder struct{ calls int }

func (c *cancelEmbedder) Model() string { return embed.Model }
func (c *cancelEmbedder) Embed(ctx context.Context, _ []string) ([][]float32, error) {
	c.calls++
	return nil, ctx.Err()
}
