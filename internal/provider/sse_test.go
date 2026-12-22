package provider

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestReadFrameReturnsReadErrorMidFrame(t *testing.T) {
	boom := errors.New("connection reset")
	body := io.MultiReader(strings.NewReader("data: {\"a\":1}\n\ndata: {\"b\""), errReader{boom})
	r := bufio.NewReader(body)
	frame, err := ReadFrame(r)
	if err != nil || frame.Data != `{"a":1}` {
		t.Fatalf("first frame = %+v, %v", frame, err)
	}
	frame, err = ReadFrame(r)
	if !errors.Is(err, boom) {
		t.Fatalf("partial frame = %+v, err = %v, want the read error", frame, err)
	}
}

func TestReadFrameDeliversFinalFrameAtCleanEOF(t *testing.T) {
	r := bufio.NewReader(strings.NewReader("data: tail"))
	frame, err := ReadFrame(r)
	if err != nil || frame.Data != "tail" {
		t.Fatalf("frame = %+v, %v", frame, err)
	}
	if _, err := ReadFrame(r); !errors.Is(err, io.EOF) {
		t.Fatalf("after final frame: %v", err)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
