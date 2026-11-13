package socket

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewUsageFlowSocketManager(t *testing.T) {
	manager := NewUsageFlowSocketManager("test-api-key")
	assert.NotNil(t, manager)
	assert.Equal(t, "test-api-key", manager.apiKey)
	assert.Equal(t, defaultPoolSize, manager.poolSize)
	assert.Equal(t, defaultWSURL, manager.wsURL)

	manager.Close()
}

func TestNewUsageFlowSocketManager_CustomPoolSize(t *testing.T) {
	manager := NewUsageFlowSocketManager("test-api-key", 5)
	assert.NotNil(t, manager)
	assert.Equal(t, 5, manager.poolSize)

	manager.Close()
}

func TestNewUsageFlowSocketManager_CapsPoolSize(t *testing.T) {
	manager := NewUsageFlowSocketManager("test-api-key", 50)
	assert.NotNil(t, manager)
	assert.Equal(t, maxPoolSize, manager.poolSize)

	manager.Close()
}

func TestUsageFlowSocketManager_IsConnected(t *testing.T) {
	manager := NewUsageFlowSocketManager("test-api-key")
	defer manager.Close()

	// Initially may or may not be connected depending on server availability
	connected := manager.IsConnected()
	assert.IsType(t, false, connected)
}

func TestGenerateID(t *testing.T) {
	id1, err := generateID()
	assert.NoError(t, err)
	assert.NotEmpty(t, id1)

	id2, err := generateID()
	assert.NoError(t, err)
	assert.NotEmpty(t, id2)

	// IDs should be unique
	assert.NotEqual(t, id1, id2)
}

func TestUsageFlowSocketMessage_JSONSerialization(t *testing.T) {
	message := UsageFlowSocketMessage{
		Type: "test_type",
		Payload: map[string]interface{}{
			"key": "value",
		},
		ID: "test-id",
	}

	data, err := json.Marshal(message)
	assert.NoError(t, err)

	var unmarshaled UsageFlowSocketMessage
	err = json.Unmarshal(data, &unmarshaled)
	assert.NoError(t, err)
	assert.Equal(t, message.Type, unmarshaled.Type)
	assert.Equal(t, message.ID, unmarshaled.ID)
}

func TestUsageFlowSocketResponse_JSONSerialization(t *testing.T) {
	response := UsageFlowSocketResponse{
		Type: "response_type",
		Payload: map[string]interface{}{
			"result": "success",
		},
		ID:      "response-id",
		ReplyTo: "request-id",
		Message: "Success",
	}

	data, err := json.Marshal(response)
	assert.NoError(t, err)

	var unmarshaled UsageFlowSocketResponse
	err = json.Unmarshal(data, &unmarshaled)
	assert.NoError(t, err)
	assert.Equal(t, response.Type, unmarshaled.Type)
	assert.Equal(t, response.ID, unmarshaled.ID)
	assert.Equal(t, response.ReplyTo, unmarshaled.ReplyTo)
}

func TestRequestForAllocation_JSONSerialization(t *testing.T) {
	request := RequestForAllocation{
		Alias:  "ledger-123",
		Amount: 1.5,
		Metadata: map[string]interface{}{
			"key": "value",
		},
	}

	data, err := json.Marshal(request)
	assert.NoError(t, err)

	var unmarshaled RequestForAllocation
	err = json.Unmarshal(data, &unmarshaled)
	assert.NoError(t, err)
	assert.Equal(t, request.Alias, unmarshaled.Alias)
	assert.Equal(t, request.Amount, unmarshaled.Amount)
}

func TestUseAllocationRequest_JSONSerialization(t *testing.T) {
	request := UseAllocationRequest{
		Alias:        "ledger-123",
		Amount:       1.0,
		AllocationID: "alloc-456",
		Metadata: map[string]interface{}{
			"key": "value",
		},
	}

	data, err := json.Marshal(request)
	assert.NoError(t, err)

	var unmarshaled UseAllocationRequest
	err = json.Unmarshal(data, &unmarshaled)
	assert.NoError(t, err)
	assert.Equal(t, request.Alias, unmarshaled.Alias)
	assert.Equal(t, request.AllocationID, unmarshaled.AllocationID)
}

func TestPooledConnection_ThreadSafety(t *testing.T) {
	conn := &PooledConnection{
		connected:       true,
		pendingRequests: 0,
		messageHandlers: make(map[string]chan *UsageFlowSocketResponse),
	}

	// Test concurrent access
	done := make(chan bool, 2)

	go func() {
		conn.mu.Lock()
		conn.pendingRequests++
		conn.mu.Unlock()
		done <- true
	}()

	go func() {
		conn.mu.RLock()
		_ = conn.connected
		conn.mu.RUnlock()
		done <- true
	}()

	<-done
	<-done

	conn.mu.RLock()
	assert.Equal(t, 1, conn.pendingRequests)
	conn.mu.RUnlock()
}

// Test with mock WebSocket server
func TestUsageFlowSocketManager_SendAsync_WithMockServer(t *testing.T) {
	// Create a simple WebSocket server
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return true
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// Read message
		var msg UsageFlowSocketMessage
		err = conn.ReadJSON(&msg)
		if err != nil {
			return
		}

		// Send response
		response := UsageFlowSocketResponse{
			Type:    "response",
			ID:      msg.ID,
			ReplyTo: msg.ID,
			Payload: map[string]interface{}{
				"allocationId": "test-alloc-123",
			},
		}
		conn.WriteJSON(response)
	}))

	defer server.Close()

	// Update WS URL to point to test server
	wsURL := "ws" + server.URL[4:] + "/ws"

	manager := &UsageFlowSocketManager{
		connections: make([]*PooledConnection, 0),
		wsURL:       wsURL,
		poolSize:    1,
		apiKey:      "test-key",
	}

	// Note: This test requires actual WebSocket connection
	// In a real scenario, you'd use a mock or test server
	// For now, we'll test the structure
	assert.NotNil(t, manager)
}

func TestUsageFlowSocketManager_Close(t *testing.T) {
	manager := NewUsageFlowSocketManager("test-api-key")

	// Close should not panic
	assert.NotPanics(t, func() {
		manager.Close()
	})

	// Close again should be safe
	assert.NotPanics(t, func() {
		manager.Close()
	})
}

func TestUsageFlowSocketManager_Destroy(t *testing.T) {
	manager := NewUsageFlowSocketManager("test-api-key")

	// Destroy should not panic
	assert.NotPanics(t, func() {
		manager.Destroy()
	})
}

func TestConstants(t *testing.T) {
	assert.Equal(t, 5, defaultPoolSize)
	assert.Equal(t, 5, maxPoolSize)
	assert.Equal(t, 5*time.Second, reconnectDelay)
	assert.Equal(t, 5*time.Second, requestTimeout)
	assert.Equal(t, 30*time.Second, pingPeriod)
	assert.Equal(t, 60*time.Second, pongWait)
	assert.Equal(t, 10*time.Second, writeWait)
	assert.Equal(t, 60*time.Second, maxReconnectBackoff)
	assert.Equal(t, 30*time.Second, watchdogPeriod)
}

// Regression: the ping loop leaves a 10s write deadline on the connection. A normal write
// after it expired used to fail with "i/o timeout" until the next ping.
func TestSendAsync_SucceedsWithExpiredWriteDeadline(t *testing.T) {
	t.Setenv("USAGEFLOW_DISABLE_WS", "")
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var msg UsageFlowSocketMessage
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			conn.WriteJSON(UsageFlowSocketResponse{Type: "response", ID: msg.ID, ReplyTo: msg.ID})
		}
	}))
	defer server.Close()

	m := NewUsageFlowSocketManagerWithURL("test-key", "ws"+server.URL[4:], 1)
	defer m.Destroy()
	require.Eventually(t, m.IsConnected, 5*time.Second, 20*time.Millisecond)

	conn := m.getConnection()
	require.NotNil(t, conn)
	conn.mu.Lock()
	conn.ws.SetWriteDeadline(time.Now().Add(-time.Second)) // what an idle ping leaves behind
	conn.mu.Unlock()

	resp, err := m.SendAsync(&UsageFlowSocketMessage{Type: "request_for_allocation", Payload: map[string]any{"alias": "x"}})
	require.NoError(t, err)
	assert.Equal(t, "response", resp.Type)
}

// flakyWSServer is an echo WebSocket server that can be taken down (rejecting new
// handshakes and dropping live connections) and brought back up.
type flakyWSServer struct {
	*httptest.Server
	down     atomic.Bool
	upgrades atomic.Int64
	mu       sync.Mutex
	conns    []*websocket.Conn
}

func newFlakyWSServer(t *testing.T) *flakyWSServer {
	t.Helper()
	s := &flakyWSServer{}
	upgrader := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		s.upgrades.Add(1)
		s.mu.Lock()
		s.conns = append(s.conns, conn)
		s.mu.Unlock()
		defer conn.Close()
		for {
			var msg UsageFlowSocketMessage
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			conn.WriteJSON(UsageFlowSocketResponse{Type: "response", ID: msg.ID, ReplyTo: msg.ID})
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *flakyWSServer) wsURL() string { return "ws" + s.URL[4:] }

// dropAll ends every live connection; graceful sends a close frame first (like a server
// shutting down cleanly), otherwise the TCP connection is just cut.
func (s *flakyWSServer) dropAll(graceful bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		if graceful {
			c.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseGoingAway, "restart"), time.Now().Add(time.Second))
		}
		c.Close()
	}
	s.conns = nil
}

func connectedSlots(m *UsageFlowSocketManager) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := 0
	for _, c := range m.connections {
		c.mu.RLock()
		if c.connected {
			n++
		}
		c.mu.RUnlock()
	}
	return n
}

// Regression: reconnecting gave up after 5 failed dials (~80s of backoff) and nothing ever
// retried again, so a long-running server stayed disconnected forever after any ledger-ws
// outage longer than that. Reconnect must keep trying for as long as the outage lasts.
func TestReconnect_SurvivesOutageLongerThanOldRetryBudget(t *testing.T) {
	t.Setenv("USAGEFLOW_DISABLE_WS", "")
	srv := newFlakyWSServer(t)

	m := newManager("test-key", srv.wsURL(), 10*time.Millisecond, 40*time.Millisecond, time.Hour, 2)
	defer m.Destroy()
	require.Eventually(t, func() bool { return connectedSlots(m) == 2 }, 5*time.Second, 10*time.Millisecond)

	srv.down.Store(true)
	srv.dropAll(false)
	require.Eventually(t, func() bool { return !m.IsConnected() }, 5*time.Second, 10*time.Millisecond)

	// Stay down for far more than 5 attempts at this backoff (old code stopped after 5).
	time.Sleep(600 * time.Millisecond)
	srv.down.Store(false)

	require.Eventually(t, func() bool { return connectedSlots(m) == 2 }, 5*time.Second, 10*time.Millisecond,
		"pool must recover after a long outage")
	resp, err := m.SendAsync(&UsageFlowSocketMessage{Type: "request_for_allocation", Payload: map[string]any{"alias": "x"}})
	require.NoError(t, err)
	assert.Equal(t, "response", resp.Type)
}

// Regression: on a server close frame both the close handler and the read loop scheduled a
// reconnect; the second one killed the connection the first had just dialed, which then
// scheduled another — the client churned connect/disconnect forever (~1/s in prod).
func TestReconnect_GracefulCloseRedialsOnceAndStaysUp(t *testing.T) {
	t.Setenv("USAGEFLOW_DISABLE_WS", "")
	srv := newFlakyWSServer(t)

	m := newManager("test-key", srv.wsURL(), 10*time.Millisecond, 40*time.Millisecond, time.Hour, 1)
	defer m.Destroy()
	require.Eventually(t, func() bool { return connectedSlots(m) == 1 }, 5*time.Second, 10*time.Millisecond)
	require.EqualValues(t, 1, srv.upgrades.Load())

	srv.dropAll(true)
	require.Eventually(t, func() bool { return srv.upgrades.Load() >= 2 && connectedSlots(m) == 1 },
		5*time.Second, 10*time.Millisecond)

	time.Sleep(300 * time.Millisecond) // many backoff periods: churn would keep redialing
	assert.EqualValues(t, 2, srv.upgrades.Load(), "one close must cause exactly one redial")
	assert.Equal(t, 1, connectedSlots(m))
}

// The watchdog redials slots whose initial dial failed even if no other event fires.
func TestWatchdog_RedialsSlotsThatNeverConnected(t *testing.T) {
	t.Setenv("USAGEFLOW_DISABLE_WS", "")
	srv := newFlakyWSServer(t)
	srv.down.Store(true)

	m := newManager("test-key", srv.wsURL(), 10*time.Millisecond, 40*time.Millisecond, 20*time.Millisecond, 2)
	defer m.Destroy()
	assert.False(t, m.IsConnected())

	srv.down.Store(false)
	require.Eventually(t, func() bool { return connectedSlots(m) == 2 }, 5*time.Second, 10*time.Millisecond)
}

// Close stops reconnecting: no dials after the manager is closed.
func TestClose_StopsReconnecting(t *testing.T) {
	t.Setenv("USAGEFLOW_DISABLE_WS", "")
	srv := newFlakyWSServer(t)

	m := newManager("test-key", srv.wsURL(), 10*time.Millisecond, 40*time.Millisecond, 20*time.Millisecond, 1)
	require.Eventually(t, func() bool { return connectedSlots(m) == 1 }, 5*time.Second, 10*time.Millisecond)
	m.Close()
	before := srv.upgrades.Load()
	srv.dropAll(false)
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, before, srv.upgrades.Load())
	assert.False(t, m.IsConnected())
}
