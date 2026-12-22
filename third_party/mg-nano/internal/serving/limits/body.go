package limits

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Config holds the entry limits.
type Config struct {
	// MaxStreams is the number of concurrent streams (SERVING_MAX_STREAMS).
	MaxStreams int
	// ByteBudget is the shared byte budget (SERVING_BYTE_BUDGET).
	ByteBudget int64
	// MaxBodyBytes caps the body as received (SERVING_MAX_BODY_BYTES).
	MaxBodyBytes int64
	// MaxDecodedBodyBytes caps the body after Content-Encoding is decoded
	// (SERVING_MAX_DECODED_BODY_BYTES).
	MaxDecodedBodyBytes int64
	// Decode accepts gzip and deflate request bodies
	// (SERVING_REQUEST_DECODE). When false any Content-Encoding other
	// than identity is rejected.
	Decode bool
}

// ConfigFromEnv reads Config. Missing variables take the defaults: 256
// streams, a 192 MiB budget, and 32 MiB raw and decoded bodies, decoding off.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	c := Config{MaxStreams: 256, ByteBudget: 192 << 20, MaxBodyBytes: 32 << 20, MaxDecodedBodyBytes: 32 << 20}
	ints := []struct {
		name string
		dst  *int64
	}{
		{"SERVING_BYTE_BUDGET", &c.ByteBudget},
		{"SERVING_MAX_BODY_BYTES", &c.MaxBodyBytes},
		{"SERVING_MAX_DECODED_BODY_BYTES", &c.MaxDecodedBodyBytes},
	}
	for _, v := range ints {
		if s := strings.TrimSpace(getenv(v.name)); s != "" {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil || n < 1 {
				return Config{}, fmt.Errorf("%s must be a positive integer", v.name)
			}
			*v.dst = n
		}
	}
	if s := strings.TrimSpace(getenv("SERVING_MAX_STREAMS")); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			return Config{}, errors.New("SERVING_MAX_STREAMS must be a positive integer")
		}
		c.MaxStreams = n
	}
	if s := strings.TrimSpace(getenv("SERVING_REQUEST_DECODE")); s != "" {
		b, err := strconv.ParseBool(s)
		if err != nil {
			return Config{}, errors.New("SERVING_REQUEST_DECODE must be true or false")
		}
		c.Decode = b
	}
	// A body is held in chunks and then copied into one slice, so its peak
	// is twice its size. With decoding the raw bytes stay while the decoded
	// ones arrive. A smaller budget would answer a body within the limits
	// with a retryable 503 on an idle server.
	need := 2 * c.MaxBodyBytes
	if c.Decode {
		need = max(need, c.MaxBodyBytes+2*c.MaxDecodedBodyBytes)
	}
	if c.ByteBudget < need {
		return Config{}, fmt.Errorf("SERVING_BYTE_BUDGET must be at least %d for these body limits", need)
	}
	return c, nil
}

// Error is a rejected request with the status and the error to send.
type Error struct {
	// Status is the HTTP status.
	Status int
	// Code is the machine code of the error, "invalid_request" except for a
	// busy budget, which has none.
	Code string
	// Param names the offending request header, "" when none.
	Param string
	// Body is {"error":{"message","type","param","code"}}.
	Body []byte
	// Message is the message inside Body.
	Message string
	// Busy marks a body the shared byte budget had no room for. Status is
	// 503 and Body is empty: the caller answers with its own overload
	// response.
	Busy bool
}

// Error implements error.
func (e *Error) Error() string { return e.Message }

// newError builds an invalid_request error in the OpenAI error object shape.
func newError(status int, message, param string) *Error {
	body := struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Param   any    `json:"param"`
			Code    string `json:"code"`
		} `json:"error"`
	}{}
	body.Error.Message = message
	body.Error.Type = "invalid_request_error"
	if param != "" {
		body.Error.Param = param
	}
	body.Error.Code = "invalid_request"
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(body)
	return &Error{Status: status, Code: "invalid_request", Param: param, Body: bytes.TrimSuffix(buf.Bytes(), []byte("\n")), Message: message}
}

// readStep is how many bytes ReadBody asks the byte budget for at a time
// while a body arrives.
const readStep = 256 << 10

// errBudgetFull stops a body read when the shared byte budget has no room
// for more of the body.
var errBudgetFull = errors.New("limits: byte budget is full")

// meter charges the bytes ReadBody holds in memory to a reservation as they
// arrive, so a client cannot make the server buffer more than the budget
// allows by declaring or streaming a large body, whether the length is
// known (Content-Length) or not (chunked), and whether or not it is
// Content-Encoded. Memory is held in proportion to bytes received, not
// bytes promised, so a stalled upload holds little. It charges the capacity
// of each buffer, not the bytes in it. The raw and the decoded bytes both
// count while both are in memory.
type meter struct {
	res  *Reservation
	live int64 // capacity of the buffers held in memory
}

// charge makes room in the reservation for a buffer of n more bytes, or
// returns errBudgetFull.
func (m *meter) charge(n int64) error {
	if need := m.live + n; need > m.res.Bytes() && !m.res.TryGrow(need-m.res.Bytes()) {
		return errBudgetFull
	}
	m.live += n
	return nil
}

// ReadBody reads the whole request body within the configured limits and
// the shared byte budget. On success it returns the reservation holding
// len(body) bytes of the budget; the caller releases it. When the budget
// cannot hold more of the body it returns an Error with Busy set.
//
// It answers 413 above MaxBodyBytes or MaxDecodedBodyBytes, 415 for a
// Content-Encoding it does not accept, and 400 for a body that does not
// decode.
func ReadBody(r *http.Request, cfg Config, budget *Budget) ([]byte, *Reservation, *Error) {
	if r.ContentLength > cfg.MaxBodyBytes {
		return nil, nil, tooLarge(cfg.MaxBodyBytes)
	}
	res, ok := budget.TryReserve(0)
	if !ok {
		return nil, nil, busy()
	}
	m := &meter{res: res}
	body, lerr := readBody(r, cfg, m)
	if lerr != nil {
		res.Release()
		return nil, nil, lerr
	}
	res.Shrink(int64(cap(body)))
	return body, res, nil
}

func readBody(r *http.Request, cfg Config, m *meter) ([]byte, *Error) {
	raw, err := m.readAtMost(r.Body, cfg.MaxBodyBytes, r.ContentLength)
	if err != nil {
		if errors.Is(err, errOverLimit) {
			return nil, tooLarge(cfg.MaxBodyBytes)
		}
		if errors.Is(err, errBudgetFull) {
			return nil, busy()
		}
		return nil, newError(400, "Could not read the request body", "")
	}
	enc := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	if enc == "" || enc == "identity" {
		if int64(len(raw)) > cfg.MaxDecodedBodyBytes {
			return nil, tooLarge(cfg.MaxDecodedBodyBytes)
		}
		return raw, nil
	}
	if !cfg.Decode || (enc != "gzip" && enc != "deflate") {
		return nil, newError(415, "Unsupported Content-Encoding: "+enc, "content-encoding")
	}
	var dec io.ReadCloser
	if enc == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, newError(400, "Request body is not valid gzip", "content-encoding")
		}
		dec = zr
	} else if zr, err := zlib.NewReader(bytes.NewReader(raw)); err == nil {
		// HTTP "deflate" is the zlib format (RFC 9110 8.4.1.2).
		dec = zr
	} else {
		// Some senders write a raw DEFLATE stream instead; browsers and
		// curl accept both.
		dec = flate.NewReader(bytes.NewReader(raw))
	}
	defer dec.Close()
	out, err := m.readAtMost(dec, cfg.MaxDecodedBodyBytes, 0)
	if errors.Is(err, errOverLimit) {
		return nil, tooLarge(cfg.MaxDecodedBodyBytes)
	}
	if errors.Is(err, errBudgetFull) {
		return nil, busy()
	}
	if err != nil {
		return nil, newError(400, "Request body could not be decoded as "+enc, "content-encoding")
	}
	return out, nil
}

var errOverLimit = errors.New("over limit")

// readAtMost reads all of src, failing with errOverLimit past limit bytes.
// It reads into chunks, each charged to the meter before it is allocated
// and sized by what has arrived, then copies them into one slice, charging
// that slice while the chunks are still held. hint is the expected size
// (Content-Length) of a first chunk for a small body, 0 when unknown; it
// is never charged beyond readStep, so a declared length alone holds little.
func (m *meter) readAtMost(src io.Reader, limit, hint int64) ([]byte, error) {
	var chunks [][]byte
	var total, held int64
	for eof := false; !eof; {
		size := min(max(total, 512), readStep)
		if total == 0 && hint > 0 {
			size = min(hint+1, readStep)
		}
		size = min(size, limit+1-total)
		if size <= 0 {
			return nil, errOverLimit
		}
		if err := m.charge(size); err != nil {
			return nil, err
		}
		held += size
		buf := make([]byte, size)
		n := 0
		for n < len(buf) {
			k, err := src.Read(buf[n:])
			n += k
			if err == io.EOF {
				eof = true
				break
			}
			if err != nil {
				return nil, err
			}
		}
		total += int64(n)
		if n > 0 {
			chunks = append(chunks, buf[:n])
		}
	}
	switch {
	case total > limit:
		return nil, errOverLimit
	case len(chunks) == 0:
		return []byte{}, nil
	case len(chunks) == 1:
		return chunks[0], nil
	}
	if err := m.charge(total); err != nil {
		return nil, err
	}
	out := make([]byte, 0, total)
	for _, c := range chunks {
		out = append(out, c...)
	}
	m.live -= held
	return out, nil
}

// busy is the answer when the shared byte budget has no room for the body.
func busy() *Error {
	return &Error{Status: http.StatusServiceUnavailable, Message: "request byte budget is full", Busy: true}
}

func tooLarge(limit int64) *Error {
	return newError(413, "Request body is larger than "+strconv.FormatInt(limit, 10)+" bytes", "content-length")
}
