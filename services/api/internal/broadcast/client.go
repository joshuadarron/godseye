package broadcast

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/joshuadarron/godseye/services/api/internal/models"

	"nhooyr.io/websocket"
)

// Client represents a connected WebSocket client.
type Client struct {
	conn *websocket.Conn
	send chan []byte
	// sendMu guards closed and every send on, and close of, the send channel.
	sendMu sync.Mutex
	closed bool
	b      *Broadcaster
	bounds atomic.Pointer[models.ViewportBounds]

	// snapshotDue wakes WritePump to send a snapshot, and fullSnapshot widens
	// the next one from the spatial layers to all of them.
	snapshotDue  chan struct{}
	fullSnapshot atomic.Bool

	// UserID is the authenticated user's ID, if a valid token was provided
	// during the WebSocket upgrade. Empty string means anonymous.
	UserID string
}

// NewClient creates a new Client with a buffered send channel.
func NewClient(conn *websocket.Conn, b *Broadcaster) *Client {
	return &Client{
		conn:        conn,
		send:        make(chan []byte, 64),
		b:           b,
		snapshotDue: make(chan struct{}, 1),
	}
}

// Bounds returns the client's current viewport bounds, or nil if not yet reported.
func (c *Client) Bounds() *models.ViewportBounds {
	return c.bounds.Load()
}

// requestSnapshot asks WritePump to send the current state. Requests made before
// it gets there are merged into one.
func (c *Client) requestSnapshot(everything bool) {
	if everything {
		c.fullSnapshot.Store(true)
	}
	select {
	case c.snapshotDue <- struct{}{}:
	default:
	}
}

// writeSnapshot sends the current state. It writes to the connection directly,
// because a large snapshot would overflow the send buffer and get the client
// dropped as slow.
func (c *Client) writeSnapshot(ctx context.Context) error {
	// Messages already waiting are older than the snapshot, so they go first.
	for range len(c.send) {
		msg, ok := <-c.send
		if !ok {
			return errors.New("client unregistered")
		}
		if err := c.write(ctx, msg); err != nil {
			return err
		}
	}
	for _, msg := range c.b.snapshot(c.Bounds(), c.fullSnapshot.Swap(false)) {
		if err := c.write(ctx, msg); err != nil {
			return err
		}
	}
	return nil
}

// write sends one message, giving up after 10 seconds.
func (c *Client) write(ctx context.Context, msg []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.conn.Write(ctx, websocket.MessageText, msg)
}

// trySend queues a message without blocking and reports whether the client kept
// up. A client that has already disconnected counts as having kept up: there is
// nothing left to send it and nothing to drop.
func (c *Client) trySend(msg []byte) bool {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.closed {
		return true
	}
	select {
	case c.send <- msg:
		return true
	default:
		return false
	}
}

// closeSend closes the send channel, which makes WritePump exit.
func (c *Client) closeSend() {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.send)
	}
}

// WritePump reads messages from the send channel and writes them to the WebSocket connection.
func (c *Client) WritePump(ctx context.Context) {
	defer func() {
		c.conn.Close(websocket.StatusNormalClosure, "write pump exiting")
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.snapshotDue:
			if err := c.writeSnapshot(ctx); err != nil {
				slog.Warn("failed to write snapshot to websocket", "error", err)
				return
			}
		case msg, ok := <-c.send:
			if !ok {
				// Send channel was closed.
				return
			}

			if err := c.write(ctx, msg); err != nil {
				slog.Warn("failed to write to websocket", "error", err)
				return
			}
		}
	}
}

// ReadPump reads messages from the WebSocket connection and processes client commands.
func (c *Client) ReadPump(ctx context.Context) {
	defer func() {
		c.b.Unregister(c)
		c.conn.Close(websocket.StatusNormalClosure, "read pump exiting")
	}()

	c.conn.SetReadLimit(64 * 1024) // 64 KB max message size from clients.

	for {
		_, data, err := c.conn.Read(ctx)
		if err != nil {
			// Client disconnected or error occurred.
			slog.Debug("client read error, disconnecting", "error", err)
			return
		}

		// Parse incoming messages to handle viewport updates.
		var envelope struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			continue
		}

		switch envelope.Type {
		case "viewport":
			var msg models.ViewportMessage
			if err := json.Unmarshal(data, &msg); err != nil {
				slog.Warn("failed to parse viewport message", "error", err)
				continue
			}
			b := msg.Bounds
			c.bounds.Store(&b)
			c.requestSnapshot(false)
			slog.Debug("client viewport updated",
				"west", b.West, "south", b.South,
				"east", b.East, "north", b.North)
		}
	}
}
