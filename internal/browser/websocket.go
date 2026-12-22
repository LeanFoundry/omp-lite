//go:build !wsxnet

package browser

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	// maxWSFrameBytes and maxWSMessageBytes cap one frame and one reassembled
	// message so a hostile endpoint cannot force unbounded allocation.
	maxWSFrameBytes   = 16 << 20
	maxWSMessageBytes = 16 << 20
)

// wsConn is the minimal WebSocket surface the CDP probe needs.
type wsConn interface {
	WriteText([]byte) error
	ReadMessage() ([]byte, error)
	Close() error
}

// Socket deadlines. A peer that stops reading or writing must surface as an
// error instead of blocking the writer lock or the read loop forever. The
// client pings every wsPingInterval so an idle but healthy peer keeps
// answering within wsReadTimeout.
var (
	wsWriteTimeout = 10 * time.Second
	wsReadTimeout  = 90 * time.Second
	wsPingInterval = 30 * time.Second
)

// oversizePrefixBytes is how much of a too-large message ReadMessage keeps so
// the caller can still read the response id.
const oversizePrefixBytes = 256

// frameTooLargeError reports a frame over maxWSFrameBytes. The header and mask
// are consumed; remaining payload bytes are still on the wire.
type frameTooLargeError struct {
	fin       bool
	opcode    byte
	masked    bool
	mask      [4]byte
	remaining uint64
}

func (e *frameTooLargeError) Error() string { return "websocket: frame too large" }

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

type wsClient struct {
	conn      net.Conn
	br        *bufio.Reader
	wmu       sync.Mutex
	done      chan struct{}
	closeOnce sync.Once
}

func dialWS(ctx context.Context, rawURL string) (wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "ws" {
		return nil, fmt.Errorf("websocket: unsupported scheme %q (only ws is needed for the loopback CDP endpoint)", u.Scheme)
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)
	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	request := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(conn, request); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 64*1024)
	req := &http.Request{Method: http.MethodGet}
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, fmt.Errorf("websocket: handshake status %d", resp.StatusCode)
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	want := base64.StdEncoding.EncodeToString(sum[:])
	if got := resp.Header.Get("Sec-WebSocket-Accept"); got != want {
		conn.Close()
		return nil, fmt.Errorf("websocket: bad accept header %q", got)
	}
	// The handshake used a short deadline; a CDP session outlives it.
	if err := conn.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return nil, err
	}
	c := &wsClient{conn: conn, br: br, done: make(chan struct{})}
	go c.keepAlive()
	return c, nil
}

// writeFrame writes one frame under the writer lock with a write deadline.
func (c *wsClient) writeFrame(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	return writeWSFrame(c.conn, opcode, payload)
}

// keepAlive pings the peer until the client closes; each pong is a frame that
// refreshes the read deadline.
func (c *wsClient) keepAlive() {
	ticker := time.NewTicker(wsPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if c.writeFrame(0x9, nil) != nil {
				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *wsClient) WriteText(payload []byte) error {
	return c.writeFrame(0x1, payload)
}

// ReadMessage returns one message. A message over the size caps is drained and
// discarded; it returns its leading bytes with errMessageTooLarge and leaves the
// connection usable.
func (c *wsClient) ReadMessage() ([]byte, error) {
	var message []byte
	oversized := false
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
		fin, opcode, payload, err := readWSFrame(c.br)
		if err != nil {
			var big *frameTooLargeError
			if !errors.As(err, &big) || big.opcode >= 0x8 || big.remaining > math.MaxInt64 {
				return nil, err
			}
			if !oversized {
				oversized = true
				if len(message) == 0 {
					message, _ = c.br.Peek(oversizePrefixBytes)
					message = append([]byte(nil), message...)
					if big.masked {
						for i := range message {
							message[i] ^= big.mask[i%4]
						}
					}
				}
				message = clipPrefix(message)
			}
			if _, err := io.CopyN(io.Discard, c.br, int64(big.remaining)); err != nil {
				return nil, err
			}
			if big.fin {
				return message, errMessageTooLarge
			}
			continue
		}
		switch opcode {
		case 0x0, 0x1, 0x2:
			if !oversized && len(message)+len(payload) > maxWSMessageBytes {
				oversized = true
				message = clipPrefix(message)
				if len(message) == 0 {
					message = clipPrefix(payload)
				}
			}
			if oversized {
				if fin {
					return message, errMessageTooLarge
				}
				continue
			}
			message = append(message, payload...)
			if fin {
				return message, nil
			}
		case 0x8:
			// Complete the close handshake and stop the keepalive pings.
			_ = c.writeFrame(0x8, payload)
			c.closeOnce.Do(func() { close(c.done) })
			return nil, io.EOF
		case 0x9:
			if err := c.writeFrame(0xA, payload); err != nil {
				return nil, err
			}
		case 0xA:
			// Pong: ignore.
		default:
			return nil, fmt.Errorf("websocket: unexpected opcode %d", opcode)
		}
	}
}

func (c *wsClient) Close() error {
	c.closeOnce.Do(func() { close(c.done) })
	return c.conn.Close()
}

func writeWSFrame(w io.Writer, opcode byte, payload []byte) error {
	var header [14]byte
	header[0] = 0x80 | opcode
	length := len(payload)
	headerLen := 0
	switch {
	case length < 126:
		header[1] = 0x80 | byte(length)
		headerLen = 2
	case length <= 0xffff:
		header[1] = 0x80 | 126
		binary.BigEndian.PutUint16(header[2:], uint16(length))
		headerLen = 4
	default:
		header[1] = 0x80 | 127
		binary.BigEndian.PutUint64(header[2:], uint64(length))
		headerLen = 10
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	copy(header[headerLen:], mask[:])
	headerLen += 4
	masked := make([]byte, length)
	for i := range masked {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := w.Write(header[:headerLen]); err != nil {
		return err
	}
	_, err := w.Write(masked)
	return err
}

func clipPrefix(b []byte) []byte {
	if len(b) > oversizePrefixBytes {
		b = b[:oversizePrefixBytes]
	}
	return append([]byte(nil), b...)
}

func readWSFrame(br *bufio.Reader) (fin bool, opcode byte, payload []byte, err error) {
	first, err := br.ReadByte()
	if err != nil {
		return false, 0, nil, err
	}
	second, err := br.ReadByte()
	if err != nil {
		return false, 0, nil, err
	}
	fin = first&0x80 != 0
	opcode = first & 0x0f
	masked := second&0x80 != 0
	length := int(second & 0x7f)
	var size uint64
	tooLarge := false
	switch length {
	case 126:
		var buf [2]byte
		if _, err := io.ReadFull(br, buf[:]); err != nil {
			return false, 0, nil, err
		}
		length = int(binary.BigEndian.Uint16(buf[:]))
	case 127:
		var buf [8]byte
		if _, err := io.ReadFull(br, buf[:]); err != nil {
			return false, 0, nil, err
		}
		size = binary.BigEndian.Uint64(buf[:])
		if size > maxWSFrameBytes {
			tooLarge = true
		}
		length = int(size)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	if tooLarge {
		return false, 0, nil, &frameTooLargeError{fin: fin, opcode: opcode, masked: masked, mask: mask, remaining: size}
	}
	payload = make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return fin, opcode, payload, nil
}
