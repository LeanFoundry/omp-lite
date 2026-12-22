package testutil

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestServerHandlerStillReadsBody(t *testing.T) {
	var seen string
	s := NewServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = string(body)
	})
	resp, err := http.Post(s.URL, "text/plain", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if seen != "payload" || s.LastBody() != "payload" {
		t.Fatalf("handler saw %q, recorded %q", seen, s.LastBody())
	}
}

// Run with -race: the recorded request is written by the server goroutine
// while the test reads it.
func TestServerRecordingIsSafeToReadWhileServing(t *testing.T) {
	s := NewServer(t, func(w http.ResponseWriter, r *http.Request) {})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20; i++ {
			resp, err := http.Post(s.URL, "text/plain", strings.NewReader("payload"))
			if err != nil {
				return
			}
			resp.Body.Close()
		}
	}()
	for {
		select {
		case <-done:
			if s.LastBody() != "payload" || s.LastHeaders().Get("Content-Type") != "text/plain" {
				t.Fatalf("recorded %q %v", s.LastBody(), s.LastHeaders())
			}
			return
		default:
			_ = s.LastBody()
			_ = s.LastHeaders()
		}
	}
}
