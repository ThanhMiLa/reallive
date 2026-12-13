package ws

import (
	"context"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"reallive/chat-service/internal/auth"
)

const (
	defaultSendBufferSize = 64
	defaultInBufferSize   = 64
	defaultPingInterval   = 25 * time.Second
	defaultWriteTimeout   = 10 * time.Second
)

// Client manages a single authenticated WebSocket connection with isolated read,
// sequential inbound processing, and buffered non-blocking write/ping loops.
type Client struct {
	id           string
	conn         *websocket.Conn
	sendCh       chan []byte
	inCh         chan []byte
	done         chan struct{}
	ctx          context.Context
	cancel       context.CancelFunc
	doneOnce     sync.Once
	closeOnce    sync.Once
	pingInterval time.Duration
	writeTimeout time.Duration

	mu        sync.RWMutex
	principal auth.Principal
}

func newClient(conn *websocket.Conn, principal auth.Principal, pingInterval, writeTimeout time.Duration) *Client {
	if pingInterval <= 0 {
		pingInterval = defaultPingInterval
	}
	if writeTimeout <= 0 {
		writeTimeout = defaultWriteTimeout
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Client{
		id:           uuid.NewString(),
		conn:         conn,
		sendCh:       make(chan []byte, defaultSendBufferSize),
		inCh:         make(chan []byte, defaultInBufferSize),
		done:         make(chan struct{}),
		ctx:          ctx,
		cancel:       cancel,
		pingInterval: pingInterval,
		writeTimeout: writeTimeout,
		principal:    principal,
	}
}

// ID returns the unique connection identifier.
func (c *Client) ID() string {
	return c.id
}

// Principal returns the client's current authenticated principal.
func (c *Client) Principal() auth.Principal {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.principal
}

func (c *Client) setPrincipal(p auth.Principal) {
	c.mu.Lock()
	c.principal = p
	c.mu.Unlock()
}

// IsConnected reports whether the client has not been closed.
func (c *Client) IsConnected() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// Context returns a context cancelled when the client closes.
func (c *Client) Context() context.Context {
	return c.ctx
}

// Send enqueues payload for asynchronous transmission. If the send buffer is full
// (slow consumer), the client is closed asynchronously and Send returns false without blocking.
func (c *Client) Send(payload []byte) bool {
	select {
	case <-c.done:
		return false
	default:
	}

	select {
	case c.sendCh <- payload:
		return true
	case <-c.done:
		return false
	default:
		go c.Close(websocket.StatusPolicyViolation, "slow consumer")
		return false
	}
}

// Close closes the client connection cleanly with an RFC 6455 close frame
// before cancelling internal client loops.
func (c *Client) Close(code websocket.StatusCode, reason string) {
	c.doneOnce.Do(func() {
		close(c.done)
	})
	c.closeOnce.Do(func() {
		if c.conn != nil {
			_ = c.conn.Close(code, reason)
		}
		c.cancel()
	})
}

// CloseNow forcefully aborts the underlying connection without waiting for a close handshake.
func (c *Client) CloseNow() {
	c.doneOnce.Do(func() {
		close(c.done)
	})
	c.cancel()
	if c.conn != nil {
		_ = c.conn.CloseNow()
	}
}

func (c *Client) writeLoop() {
	ticker := time.NewTicker(c.pingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.done:
			return
		case payload := <-c.sendCh:
			writeCtx, cancel := context.WithTimeout(c.ctx, c.writeTimeout)
			err := c.conn.Write(writeCtx, websocket.MessageText, payload)
			cancel()
			if err != nil {
				c.Close(websocket.StatusGoingAway, "write failed")
				return
			}
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(c.ctx, c.writeTimeout)
			err := c.conn.Ping(pingCtx)
			cancel()
			if err != nil {
				c.Close(websocket.StatusGoingAway, "ping timeout")
				return
			}
		}
	}
}

func (c *Client) readLoop() {
	defer close(c.inCh)
	defer c.Close(websocket.StatusNormalClosure, "")

	for {
		msgType, payload, err := c.conn.Read(c.ctx)
		if err != nil {
			return
		}
		if msgType != websocket.MessageText {
			continue
		}
		select {
		case c.inCh <- payload:
		case <-c.done:
			return
		}
	}
}

func (c *Client) processLoop(handle func(*Client, []byte)) {
	for {
		select {
		case <-c.done:
			return
		case payload, ok := <-c.inCh:
			if !ok {
				return
			}
			handle(c, payload)
		}
	}
}
