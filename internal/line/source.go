package line

import (
	"bufio"
	"context"
	"io"
)

type readResult struct {
	line string
	err  error
}

// promptSource is the single owner of the stdin reader. One pump goroutine
// reads lines; prompts and ask answers drain the channel, so cancellation never
// leaves a second reader competing for the next line.
type promptSource struct {
	ch chan readResult
}

func newPromptSource(r *bufio.Reader) *promptSource {
	s := &promptSource{ch: make(chan readResult, 1)}
	go func() {
		for {
			text, err := readPrompt(r)
			if err != nil {
				s.ch <- readResult{line: text, err: err}
				close(s.ch)
				return
			}
			s.ch <- readResult{line: text}
		}
	}()
	return s
}

func (s *promptSource) Read(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res, ok := <-s.ch:
		if !ok {
			return "", io.EOF
		}
		return res.line, res.err
	}
}
