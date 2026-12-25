package desktopvm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

type QMPClient struct {
	mu   sync.Mutex
	conn net.Conn
	r    *bufio.Reader
}

func NewQMPClient(ctx context.Context, conn net.Conn) (*QMPClient, error) {
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
		defer func() { _ = conn.SetDeadline(time.Time{}) }()
	}
	c := &QMPClient{conn: conn, r: bufio.NewReader(conn)}
	if _, err := c.readMessage(); err != nil {
		return nil, fmt.Errorf("qmp greeting: %w", err)
	}
	if _, err := c.Execute(ctx, "qmp_capabilities", nil); err != nil {
		return nil, fmt.Errorf("qmp_capabilities: %w", err)
	}
	return c, nil
}

func (c *QMPClient) Close() error { return c.conn.Close() }

func (c *QMPClient) readMessage() (map[string]any, error) {
	for {
		line, err := c.r.ReadBytes('\n')
		if err != nil {
			return nil, err
		}
		var msg map[string]any
		if err := json.Unmarshal(line, &msg); err != nil {
			return nil, err
		}
		if _, isEvent := msg["event"]; !isEvent {
			return msg, nil
		}
	}
}

func (c *QMPClient) Execute(ctx context.Context, cmd string, args map[string]any) (any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.conn.SetDeadline(dl)
	}
	req := map[string]any{"execute": cmd}
	if len(args) > 0 {
		req["arguments"] = args
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := c.conn.Write(append(raw, '\n')); err != nil {
		return nil, err
	}
	resp, err := c.readMessage()
	if err != nil {
		return nil, err
	}
	if errObj, ok := resp["error"]; ok {
		return nil, fmt.Errorf("qmp %s error: %v", cmd, errObj)
	}
	if ret, ok := resp["return"]; ok {
		return ret, nil
	}
	return nil, errors.New("unexpected qmp response")
}

func (c *QMPClient) SendKey(ctx context.Context, qcode string, down bool) error {
	_, err := c.Execute(ctx, "input-send-event", map[string]any{
		"events": []map[string]any{{"type": "key", "data": map[string]any{"down": down, "key": map[string]any{"type": "qcode", "data": qcode}}}},
	})
	return err
}

func (c *QMPClient) Stop(ctx context.Context) error { _, err := c.Execute(ctx, "stop", nil); return err }
func (c *QMPClient) Cont(ctx context.Context) error { _, err := c.Execute(ctx, "cont", nil); return err }
func (c *QMPClient) Quit(ctx context.Context) error { _, err := c.Execute(ctx, "quit", nil); return err }
