//go:build wsxnet

package browser

import (
	"context"
	"net"
	"net/url"
	"time"

	"golang.org/x/net/websocket"
)

// wsConn is the minimal WebSocket surface the CDP probe needs.
type wsConn interface {
	WriteText([]byte) error
	ReadMessage() ([]byte, error)
	Close() error
}

// xnetWriteTimeout matches the default build's write deadline so a peer that
// stops reading cannot hold the client's writer lock forever. There is no read
// deadline: x/net has no ping API to keep an idle connection answering.
const xnetWriteTimeout = 10 * time.Second

type xnetConn struct {
	conn *websocket.Conn
}

func dialWS(ctx context.Context, rawURL string) (wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	origin := "http://" + u.Host
	cfg, err := websocket.NewConfig(rawURL, origin)
	if err != nil {
		return nil, err
	}
	// Match the default build: 10s to dial, 20s for dial plus handshake, and the
	// caller's context cancels either.
	cfg.Dialer = &net.Dialer{Timeout: 10 * time.Second}
	dialCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	conn, err := cfg.DialContext(dialCtx)
	if err != nil {
		return nil, err
	}
	conn.PayloadType = websocket.TextFrame
	conn.MaxPayloadBytes = 16 << 20
	return &xnetConn{conn: conn}, nil
}

func (c *xnetConn) WriteText(payload []byte) error {
	_ = c.conn.SetWriteDeadline(time.Now().Add(xnetWriteTimeout))
	_, err := c.conn.Write(payload)
	return err
}

func (c *xnetConn) ReadMessage() ([]byte, error) {
	// Conn.Read returns whatever one read yields, not a whole message.
	var message []byte
	if err := websocket.Message.Receive(c.conn, &message); err != nil {
		return nil, err
	}
	return message, nil
}

func (c *xnetConn) Close() error { return c.conn.Close() }
