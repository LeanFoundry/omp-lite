package acp

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"omp-lite/internal/ompwire"
)

// At disconnect, a queued prompt whose predecessor gave up waiting must not
// start while the first turn is still unwinding.
func TestQueuedPromptsNeverOverlapAtDisconnect(t *testing.T) {
	overlaps := 0
	for i := 0; i < 40; i++ {
		var active, peak atomic.Int32
		f := &fakeFactory{run: func(ctx context.Context, prompt string, emit func(ompwire.Event)) error {
			n := active.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(30 * time.Millisecond) // a turn slow to unwind
			active.Add(-1)
			return ctx.Err()
		}}
		a := &Agent{conn: NewConn(nil, io.Discard), o: Options{Factory: f}, sessions: map[string]*record{}, disposeWait: time.Second}
		if _, err := a.newSession(json.RawMessage(`{"cwd":"/w"}`)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		raw := json.RawMessage(`{"sessionId":"s1","prompt":[{"type":"text","text":"hi"}]}`)
		var wg sync.WaitGroup
		var late context.Context
		for j := 0; j < 3; j++ {
			pctx := a.admit(ctx, "session/prompt", raw)
			if j == 2 {
				late = pctx // admitted by the reader; its goroutine is scheduled late
				break
			}
			wg.Add(1)
			go func() { defer wg.Done(); a.prompt(pctx, raw) }()
			time.Sleep(2 * time.Millisecond)
		}
		cancel() // the client disconnected
		time.Sleep(2 * time.Millisecond)
		wg.Add(1)
		go func() { defer wg.Done(); a.prompt(late, raw) }()
		wg.Wait()
		if peak.Load() > 1 {
			overlaps++
		}
	}
	t.Logf("iterations with two turns at once: %d of 40", overlaps)
	if overlaps > 0 {
		t.Errorf("RACE: two turns of one session ran at once")
	}
}
