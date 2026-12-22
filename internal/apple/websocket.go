package apple

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// bridgeSocket is the push connection; tests substitute a fake.
type bridgeSocket interface {
	send([]byte) error
	read(time.Duration) ([]byte, error)
	close()
}

const maxFrame = 1 << 20

// wsConn is a minimal client: binary messages, fragments, ping and close.
type wsConn struct {
	c net.Conn
	r *bufio.Reader
}

func dialPush(ctx context.Context, rawURL, origin string) (bridgeSocket, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "wss" || !domainMatch(u.Hostname(), "push.apple.com") {
		return nil, errors.New("unexpected push service address")
	}
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second}}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), "443"))
	if err != nil {
		return nil, fmt.Errorf("push service: %w", err)
	}
	ws, err := wsHandshake(c, u, origin)
	if err != nil {
		c.Close()
		return nil, err
	}
	return ws, nil
}

func wsHandshake(c net.Conn, u *url.URL, origin string) (*wsConn, error) {
	var nonce [16]byte
	rand.Read(nonce[:])
	key := base64.StdEncoding.EncodeToString(nonce[:])
	c.SetDeadline(time.Now().Add(30 * time.Second))
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nOrigin: %s\r\nUser-Agent: %s\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n\r\n",
		u.RequestURI(), u.Hostname(), origin, userAgent, key)
	ws := &wsConn{c, bufio.NewReader(c)}
	res, err := http.ReadResponse(ws.r, nil)
	if err != nil {
		return nil, fmt.Errorf("push service: %w", err)
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if res.StatusCode != 101 || res.Header.Get("Sec-WebSocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) {
		return nil, fmt.Errorf("push service refused the connection (HTTP %d)", res.StatusCode)
	}
	return ws, nil
}

func (w *wsConn) frame(op byte, p []byte) error {
	h := []byte{0x80 | op}
	switch {
	case len(p) < 126:
		h = append(h, 0x80|byte(len(p)))
	case len(p) < 65536:
		h = binary.BigEndian.AppendUint16(append(h, 0x80|126), uint16(len(p)))
	default:
		h = binary.BigEndian.AppendUint64(append(h, 0x80|127), uint64(len(p)))
	}
	var mask [4]byte
	rand.Read(mask[:])
	h = append(h, mask[:]...)
	for i, b := range p {
		h = append(h, b^mask[i%4])
	}
	w.c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := w.c.Write(h)
	return err
}

func (w *wsConn) send(p []byte) error { return w.frame(2, p) }

func (w *wsConn) read(timeout time.Duration) ([]byte, error) {
	w.c.SetReadDeadline(time.Now().Add(timeout))
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(w.r, h[:]); err != nil {
			return nil, err
		}
		n := uint64(h[1] & 0x7f)
		if n == 126 {
			var b [2]byte
			if _, err := io.ReadFull(w.r, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		} else if n == 127 {
			var b [8]byte
			if _, err := io.ReadFull(w.r, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if h[1]&0x80 != 0 || n > maxFrame || uint64(len(msg))+n > maxFrame {
			return nil, errors.New("malformed push frame")
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(w.r, p); err != nil {
			return nil, err
		}
		switch h[0] & 0x0f {
		case 8:
			return nil, errors.New("the push service closed the connection")
		case 9:
			if err := w.frame(10, p); err != nil {
				return nil, err
			}
		case 10:
		case 0, 1, 2:
			msg = append(msg, p...)
			if h[0]&0x80 != 0 {
				return msg, nil
			}
		default:
			return nil, errors.New("unsupported push frame")
		}
	}
}

func (w *wsConn) close() { w.frame(8, nil); w.c.Close() }
