//go:build windows

package data1c

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

type RelayEndpointFunc func(ctx context.Context) (wsURL string, headers http.Header, ok bool, err error)

// RelayClient maintains an outbound WebSocket reverse-relay session to a BSLHub (local or remote).
type RelayClient struct {
	name       string
	clientID   string
	pm         *PublicationManager
	filter     func(DataSourceConfig) bool
	endpointFn RelayEndpointFunc
	wakeCh     chan struct{}
	onStatus   func(connected bool, detail string)
}

func NewRelayClient(
	name, clientID string,
	pm *PublicationManager,
	filter func(DataSourceConfig) bool,
	endpointFn RelayEndpointFunc,
	onStatus func(connected bool, detail string),
) *RelayClient {
	return &RelayClient{
		name:       name,
		clientID:   clientID,
		pm:         pm,
		filter:     filter,
		endpointFn: endpointFn,
		wakeCh:     make(chan struct{}, 1),
		onStatus:   onStatus,
	}
}

func (r *RelayClient) NotifyStateChanged() {
	select {
	case r.wakeCh <- struct{}{}:
	default:
	}
}

func (r *RelayClient) Run(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		wsURL, headers, ok, err := r.endpointFn(ctx)
		if !ok || err != nil || wsURL == "" {
			if r.onStatus != nil {
				r.onStatus(false, "")
			}
			select {
			case <-ctx.Done():
				return
			case <-r.wakeCh:
			case <-time.After(3 * time.Second):
			}
			continue
		}

		// Do not connect unless at least one source is enabled for this relay target.
		if len(r.pm.ListInfos(r.filter)) == 0 {
			if r.onStatus != nil {
				r.onStatus(false, "")
			}
			select {
			case <-ctx.Done():
				return
			case <-r.wakeCh:
			case <-time.After(5 * time.Second):
			}
			continue
		}

		connected := r.runOnce(ctx, wsURL, headers)
		if connected {
			backoff = time.Second
		} else {
			if backoff < 30*time.Second {
				backoff *= 2
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-r.wakeCh:
			backoff = time.Second
		case <-time.After(backoff):
		}
	}
}

func (r *RelayClient) runOnce(ctx context.Context, wsURL string, headers http.Header) bool {
	dialCtx, cancelDial := context.WithTimeout(ctx, 12*time.Second)
	conn, err := dialWS(dialCtx, wsURL, headers)
	cancelDial()
	if err != nil {
		if r.onStatus != nil {
			r.onStatus(false, err.Error())
		}
		return false
	}
	defer func() {
		_ = sendFrame(conn, RelayFrame{Type: "drain"})
		_ = conn.Close()
		if r.onStatus != nil {
			r.onStatus(false, "")
		}
	}()

	// Send initial register frame BEFORE reporting connected to UI.
	if err := sendFrame(conn, RelayFrame{
		Type:     "register",
		ClientID: r.clientID,
		Sources:  r.pm.ListInfos(r.filter),
	}); err != nil {
		return false
	}

	if r.onStatus != nil {
		r.onStatus(true, wsURL)
	}

	var inflightMu sync.Mutex
	inflight := make(map[string]context.CancelFunc)
	defer func() {
		inflightMu.Lock()
		for _, cancel := range inflight {
			cancel()
		}
		inflightMu.Unlock()
	}()

	// Background loop for state updates, heartbeats, and ctx shutdown.
	auxDone := make(chan struct{})
	go func() {
		defer close(auxDone)
		hb := time.NewTicker(25 * time.Second)
		defer hb.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = conn.Close()
				return
			case <-conn.Done():
				return
			case <-r.wakeCh:
				sources := r.pm.ListInfos(r.filter)
				_ = sendFrame(conn, RelayFrame{
					Type:     "state",
					ClientID: r.clientID,
					Sources:  sources,
				})
				if len(sources) == 0 {
					_ = conn.Close()
					return
				}
			case <-hb.C:
				if err := sendFrame(conn, RelayFrame{Type: "heartbeat"}); err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()
	defer func() { <-auxDone }()

	for {
		raw, err := conn.ReadMessage(90 * time.Second)
		if err != nil {
			return true
		}
		var frame RelayFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			continue
		}
		switch frame.Type {
		case "execute":
			req := frame
			// Do not start already-expired requests.
			if req.DeadlineMs > 0 && time.Now().UnixMilli() >= req.DeadlineMs {
				_ = sendFrame(conn, RelayFrame{
					Type:         "result",
					RequestID:    req.RequestID,
					DataSourceID: req.DataSourceID,
					OK:           false,
					ErrorCode:    "deadline_exceeded",
					Error:        "request deadline already expired before execution",
				})
				continue
			}
			_ = sendFrame(conn, RelayFrame{Type: "accepted", RequestID: req.RequestID})

			reqCtx := ctx
			var reqCancel context.CancelFunc
			if req.DeadlineMs > 0 {
				reqCtx, reqCancel = context.WithDeadline(ctx, time.UnixMilli(req.DeadlineMs))
			} else {
				reqCtx, reqCancel = context.WithCancel(ctx)
			}
			inflightMu.Lock()
			inflight[req.RequestID] = reqCancel
			inflightMu.Unlock()

			go func(f RelayFrame, c context.Context, cancel context.CancelFunc) {
				defer func() {
					cancel()
					inflightMu.Lock()
					delete(inflight, f.RequestID)
					inflightMu.Unlock()
				}()
				res := r.pm.Execute(c, f.DataSourceID, f.Operation, f.Query)
				_ = sendFrame(conn, RelayFrame{
					Type:              "result",
					RequestID:         f.RequestID,
					DataSourceID:      f.DataSourceID,
					OK:                res.OK,
					StatusCode:        res.StatusCode,
					Payload:           res.Payload,
					ErrorCode:         res.ErrorCode,
					Error:             res.Error,
					RetryAfterSeconds: res.RetryAfterSeconds,
				})
			}(req, reqCtx, reqCancel)

		case "cancel":
			inflightMu.Lock()
			if cancel, ok := inflight[frame.RequestID]; ok {
				cancel()
			}
			inflightMu.Unlock()
		}
	}
}

func sendFrame(conn *wsClientConn, frame RelayFrame) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	return conn.WriteText(raw)
}
