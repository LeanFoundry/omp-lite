package extension

import (
	"context"
	"strings"
	"testing"
	"time"
)

type lineSink chan string

func (s lineSink) Write(p []byte) (int, error) { s <- string(p); return len(p), nil }
func (lineSink) Close() error                  { return nil }

// A host_request over the cap gets a denied reply instead of being left to the
// child's own timeout.
func TestHostRequestOverTheCapIsDenied(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	host := &Host{Metadata: func(context.Context) map[string]any {
		<-release
		return map[string]any{}
	}}
	sent := make(lineSink, 4)
	p := &process{
		stdin:    sent,
		writeSem: make(chan struct{}, 1),
		hostSem:  make(chan struct{}, 1),
		callCtx:  map[string]context.Context{},
		stderr:   newLineRing(maxLogLines),
		host:     host,
		manifest: &Manifest{HostServices: []string{"session_metadata"}},
		hostCtx:  context.Background(),
	}
	p.route(Frame{Type: "host_request", Request: "a", Service: "session_metadata"})
	p.route(Frame{Type: "host_request", Request: "b", Service: "session_metadata"})
	select {
	case line := <-sent:
		if !strings.Contains(line, `"requestId":"b"`) || !strings.Contains(line, "denied") || !strings.Contains(line, "too many concurrent host requests") {
			t.Fatalf("reply = %q, want request b denied as over the cap", line)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the request over the cap got no reply")
	}
}

// A line cut to 200 bytes is redacted first: a key across the cut would leave
// its head, which no longer matches the registered value.
func TestDiscardedLineIsRedactedBeforeItIsCut(t *testing.T) {
	host := &Host{}
	const key = "sk-abcdefghijklmnopqrstuvwxyz0123456789"
	host.Redactor().Add(key)
	p := &process{host: host, stderr: newLineRing(maxLogLines)}
	p.discarded("malformed frame", strings.Repeat("a", 180)+key)
	if tail := strings.Join(p.StderrTail(0), "\n"); strings.Contains(tail, key[:8]) {
		t.Fatalf("part of the key is left: %s", tail)
	}
}

// An extension repeating a call adds no record.
func TestHostRecordsEachEntryOnce(t *testing.T) {
	host := &Host{}
	for i := 0; i < 3; i++ {
		host.record(true, "a:notify")
		host.record(false, "a:config_read")
	}
	if g, d := host.Grants(), host.Denials(); len(g) != 1 || len(d) != 1 {
		t.Fatalf("grants %v, denials %v", g, d)
	}
}
