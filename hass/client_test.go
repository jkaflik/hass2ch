package hass

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/require"
)

var testUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

func testWSURL(srv *httptest.Server) string {
	return strings.Replace(srv.URL, "http://", "ws://", 1)
}

func writeJSON(t *testing.T, conn *websocket.Conn, v any) {
	t.Helper()
	payload, err := json.Marshal(v)
	if err != nil {
		t.Errorf("marshal test message: %v", err)
		return
	}
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		t.Errorf("write test message: %v", err)
	}
}

func readType(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	_, payload, err := conn.ReadMessage()
	if err != nil {
		return ""
	}
	var base BaseMessage
	if err := json.Unmarshal(payload, &base); err != nil {
		t.Errorf("unmarshal test message: %v", err)
		return ""
	}
	return base.Type
}

func init() {
	log.Logger = zerolog.Nop()
}

// TestConnectionClosedDuringAuthentication verifies that a connection closed
// before auth_ok does not wedge the client (regression test: WaitAuthenticated
// used to poll forever while the reconnect guard ignored new attempts).
func TestConnectionClosedDuringAuthentication(t *testing.T) {
	var connections atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		n := connections.Add(1)
		writeJSON(t, conn, map[string]any{"type": "auth_required", "ha_version": "test"})

		if readType(t, conn) != "auth" {
			return
		}

		if n == 1 {
			// Close connection before auth_ok, like the ingress timeout in production.
			return
		}

		writeJSON(t, conn, map[string]any{"type": "auth_ok", "ha_version": "test"})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := NewClient(
		testWSURL(srv),
		"test-token",
		WithReconnectConfig(50*time.Millisecond, 200*time.Millisecond, 1.5),
	)

	require.NoError(t, client.Connect(ctx))

	// Must return promptly with an error instead of hanging forever.
	start := time.Now()
	err := client.WaitAuthenticated(ctx)
	require.Error(t, err)
	require.Less(t, time.Since(start), time.Second)
	require.False(t, client.IsConnected())

	// The reconnect loop must keep going and eventually authenticate.
	require.Eventually(t, func() bool {
		return client.IsConnected() && connections.Load() >= 2
	}, 3*time.Second, 20*time.Millisecond)
	require.True(t, client.IsHealthy())

	require.NoError(t, client.Close())
}

// TestReconnectRestoresSubscription verifies that after a normal disconnect the
// client reconnects, restores its subscription and keeps delivering events.
func TestReconnectRestoresSubscription(t *testing.T) {
	var connections atomic.Int32
	closeFirst := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := testUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		n := connections.Add(1)
		writeJSON(t, conn, map[string]any{"type": "auth_required", "ha_version": "test"})
		if readType(t, conn) != "auth" {
			return
		}
		writeJSON(t, conn, map[string]any{"type": "auth_ok", "ha_version": "test"})

		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}

			var msg BaseMessage
			if err := json.Unmarshal(payload, &msg); err != nil {
				continue
			}
			if msg.Type != MessageTypeSubscribeEvents {
				continue
			}

			writeJSON(t, conn, map[string]any{
				"id":      msg.ID,
				"type":    "result",
				"success": true,
			})

			if n == 1 {
				<-closeFirst
				return
			}

			now := time.Now().UTC().Format(time.RFC3339Nano)
			writeJSON(t, conn, map[string]any{
				"id":   msg.ID,
				"type": "event",
				"event": map[string]any{
					"event_type": "state_changed",
					"time_fired": now,
					"data": map[string]any{
						"entity_id": "sensor.test",
						"new_state": map[string]any{
							"entity_id":    "sensor.test",
							"state":        "1",
							"attributes":   map[string]any{},
							"last_changed": now,
							"last_updated": now,
						},
					},
				},
			})
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := NewClient(
		testWSURL(srv),
		"test-token",
		WithReconnectConfig(50*time.Millisecond, 200*time.Millisecond, 1.5),
	)

	require.NoError(t, client.Connect(ctx))
	require.NoError(t, client.WaitAuthenticated(ctx))

	events, err := client.SubscribeEvents(ctx, SubscribeEventsWithEventType(EventTypeStateChanged))
	require.NoError(t, err)

	// Drop the first connection and let the client reconnect.
	close(closeFirst)

	select {
	case event := <-events:
		require.NotNil(t, event)
		require.Equal(t, "sensor.test", event.Event.Data.EntityID)
		require.GreaterOrEqual(t, connections.Load(), int32(2))
	case <-ctx.Done():
		t.Fatal("timed out waiting for event after reconnect")
	}

	require.True(t, client.IsConnected())
	require.NoError(t, client.Close())
}
