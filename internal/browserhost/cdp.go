package browserhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    string `json:"data,omitempty"`
}

type cdpMessage struct {
	ID        int64           `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *cdpError       `json:"error,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
}

type cdpEvent struct {
	Method    string
	Params    json.RawMessage
	SessionID string
}

type cdpCallResult struct {
	msg cdpMessage
	err error
}

type cdpClient struct {
	conn      *websocket.Conn
	writeMu   sync.Mutex
	mu        sync.Mutex
	nextID    atomic.Int64
	pending   map[int64]chan cdpCallResult
	events    chan cdpEvent
	closed    chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func dialCDP(ctx context.Context, wsURL string) (*cdpClient, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	conn, resp, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		return nil, fmt.Errorf("browserhost: dial CDP %s failed (status=%d): %w", wsURL, status, err)
	}
	c := &cdpClient{
		conn:    conn,
		pending: make(map[int64]chan cdpCallResult),
		events:  make(chan cdpEvent, 512),
		closed:  make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

func (c *cdpClient) readLoop() {
	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			c.fail(fmt.Errorf("browserhost: CDP read failed: %w", err))
			return
		}
		var msg cdpMessage
		if uErr := json.Unmarshal(raw, &msg); uErr != nil {
			continue
		}
		if msg.ID != 0 {
			c.mu.Lock()
			ch := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.mu.Unlock()
			if ch != nil {
				select {
				case ch <- cdpCallResult{msg: msg}:
				default:
				}
			}
			continue
		}
		if msg.Method != "" {
			select {
			case c.events <- cdpEvent{Method: msg.Method, Params: msg.Params, SessionID: msg.SessionID}:
			default:
			}
		}
	}
}

func (c *cdpClient) fail(err error) {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closeErr = err
		pending := make([]chan cdpCallResult, 0, len(c.pending))
		for id, ch := range c.pending {
			pending = append(pending, ch)
			delete(c.pending, id)
		}
		c.mu.Unlock()
		close(c.closed)
		for _, ch := range pending {
			select {
			case ch <- cdpCallResult{err: err}:
			default:
			}
		}
		_ = c.conn.Close()
	})
}

func (c *cdpClient) Events() <-chan cdpEvent {
	return c.events
}

func (c *cdpClient) Done() <-chan struct{} {
	return c.closed
}

func (c *cdpClient) Close() error {
	c.fail(errors.New("browserhost: CDP client closed"))
	return nil
}

func (c *cdpClient) Call(ctx context.Context, sessionID, method string, params any, out any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	id := c.nextID.Add(1)
	payload := map[string]any{
		"id":     id,
		"method": method,
	}
	if sessionID != "" {
		payload["sessionId"] = sessionID
	}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("browserhost: marshal CDP %s: %w", method, err)
	}
	ch := make(chan cdpCallResult, 1)
	c.mu.Lock()
	select {
	case <-c.closed:
		err := c.closeErr
		c.mu.Unlock()
		if err == nil {
			err = errors.New("browserhost: CDP connection closed")
		}
		return err
	default:
	}
	c.pending[id] = ch
	c.mu.Unlock()

	c.writeMu.Lock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	writeErr := c.conn.WriteMessage(websocket.TextMessage, raw)
	c.writeMu.Unlock()
	if writeErr != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return fmt.Errorf("browserhost: write CDP %s: %w", method, writeErr)
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return res.err
		}
		if res.msg.Error != nil {
			return fmt.Errorf("browserhost: CDP %s error %d: %s", method, res.msg.Error.Code, res.msg.Error.Message)
		}
		if out != nil && len(res.msg.Result) > 0 {
			if uErr := json.Unmarshal(res.msg.Result, out); uErr != nil {
				return fmt.Errorf("browserhost: decode CDP %s result: %w", method, uErr)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	case <-c.closed:
		err := c.closeErr
		if err == nil {
			err = errors.New("browserhost: CDP connection closed")
		}
		return err
	}
}
