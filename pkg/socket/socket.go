package socket

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	mrand "math/rand/v2"
	"os"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	defaultWSURL    = "wss://api.usageflow.io/ws"
	defaultPoolSize = 5
	maxPoolSize     = 5
	// reconnectDelay is the first wait before redialing a dropped connection; each failed dial
	// doubles it up to maxReconnectBackoff. Reconnecting never gives up: a long-lived server
	// must recover from an outage of any length (ledger-ws deploy, network blip, droplet reboot).
	reconnectDelay      = 5 * time.Second
	maxReconnectBackoff = 60 * time.Second
	// watchdogPeriod is how often every pool slot is checked and redialed if it is down — a
	// safety net for any disconnect path that did not schedule its own reconnect.
	watchdogPeriod = 30 * time.Second
	// requestTimeout must tolerate a cold identity's hot-state lookup, not just the steady-state
	// path: observed 2.1s on the first request_for_allocation right after a client reconnect
	// (hot_state_load_ms + identity_metadata_ms + policy lookups all miss cache at once), vs.
	// ~0.4s once warm. 2s clipped that cold case by ~100ms and failed every request immediately
	// after a deploy.
	requestTimeout = 5 * time.Second
	pingPeriod     = 30 * time.Second
	pongWait       = 60 * time.Second
	writeWait      = 10 * time.Second
)

// PooledConnection represents a single WebSocket connection in the pool
type PooledConnection struct {
	ws              *websocket.Conn
	connected       bool
	pendingRequests int
	index           int
	mu              sync.RWMutex
	messageHandlers map[string]chan *UsageFlowSocketResponse
}

// UsageFlowSocketManager manages a pool of WebSocket connections to UsageFlow
type UsageFlowSocketManager struct {
	connections     []*PooledConnection
	wsURL           string
	poolSize        int
	currentIndex    int
	connecting      bool
	connectionMutex sync.Mutex
	apiKey          string
	mu              sync.RWMutex

	// Reconnect state, guarded by mu. reconnecting holds the slots with a reconnect loop
	// running, so concurrent disconnect signals for one slot start a single loop.
	reconnecting map[int]bool
	closed       bool
	stopOnce     sync.Once
	closeOnce    sync.Once
	stopCh       chan struct{}

	// Timings, copied from the package constants at construction (tests shrink them).
	baseDelay  time.Duration
	maxBackoff time.Duration
	watchEvery time.Duration
}

// NewUsageFlowSocketManager creates a new WebSocket manager instance
func NewUsageFlowSocketManager(apiKey string, poolSize ...int) *UsageFlowSocketManager {
	return NewUsageFlowSocketManagerWithURL(apiKey, "", poolSize...)
}

// NewUsageFlowSocketManagerWithURL is NewUsageFlowSocketManager with an explicit
// WebSocket URL; an empty wsURL falls back to the default.
func NewUsageFlowSocketManagerWithURL(apiKey, wsURL string, poolSize ...int) *UsageFlowSocketManager {
	return newManager(apiKey, wsURL, reconnectDelay, maxReconnectBackoff, watchdogPeriod, poolSize...)
}

func newManager(apiKey, wsURL string, baseDelay, maxBackoff, watchEvery time.Duration, poolSize ...int) *UsageFlowSocketManager {
	if wsURL == "" {
		wsURL = defaultWSURL
	}
	size := defaultPoolSize
	if len(poolSize) > 0 && poolSize[0] > 0 {
		size = poolSize[0]
	}
	if size > maxPoolSize {
		size = maxPoolSize
	}

	socket := &UsageFlowSocketManager{
		connections:  make([]*PooledConnection, 0),
		wsURL:        wsURL,
		poolSize:     size,
		apiKey:       apiKey,
		reconnecting: make(map[int]bool),
		stopCh:       make(chan struct{}),
		baseDelay:    baseDelay,
		maxBackoff:   maxBackoff,
		watchEvery:   watchEvery,
	}

	// Tests / local offline mode: skip dialing so suites don't hang on reconnect loops.
	if os.Getenv("USAGEFLOW_DISABLE_WS") == "1" {
		return socket
	}

	socket.Connect()
	go socket.watchdog()
	return socket
}

// Connect establishes all WebSocket connections in the pool
func (m *UsageFlowSocketManager) Connect() error {
	if m.apiKey == "" {
		return errors.New("API key not available")
	}

	m.connectionMutex.Lock()
	defer m.connectionMutex.Unlock()

	if m.connecting {
		// Wait for existing connection attempts
		return nil
	}

	if len(m.connections) > 0 && m.IsConnected() {
		// Already connected
		return nil
	}

	m.connecting = true
	defer func() {
		m.connecting = false
	}()

	// Create all connections in parallel
	type connResult struct {
		conn  *PooledConnection
		index int
		err   error
	}

	results := make(chan connResult, m.poolSize)

	for i := 0; i < m.poolSize; i++ {
		go func(index int) {
			conn, err := m.createConnection(index)
			results <- connResult{conn: conn, index: index, err: err}
		}(i)
	}

	// Collect results
	successful := make([]*PooledConnection, 0, m.poolSize)
	failed := make([]int, 0)

	for i := 0; i < m.poolSize; i++ {
		result := <-results
		if result.err != nil {
			failed = append(failed, result.index)
		} else {
			successful = append(successful, result.conn)
		}
	}

	// Sort by index
	for i := 0; i < len(successful)-1; i++ {
		for j := i + 1; j < len(successful); j++ {
			if successful[i].index > successful[j].index {
				successful[i], successful[j] = successful[j], successful[i]
			}
		}
	}

	m.mu.Lock()
	m.connections = successful
	m.mu.Unlock()

	// Retry failed connections in background (until they succeed or the manager is closed)
	for _, index := range failed {
		m.scheduleReconnect(index, nil)
	}

	return nil
}

// createConnection creates a single WebSocket connection
func (m *UsageFlowSocketManager) createConnection(index int) (*PooledConnection, error) {
	if m.apiKey == "" {
		return nil, errors.New("API key not available")
	}

	headers := make(map[string][]string)
	headers["x-usage-key"] = []string{m.apiKey}

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	conn, _, err := dialer.Dial(m.wsURL, headers)
	if err != nil {
		return nil, fmt.Errorf("failed to dial WebSocket: %w", err)
	}

	pooledConn := &PooledConnection{
		ws:              conn,
		connected:       true,
		pendingRequests: 0,
		index:           index,
		messageHandlers: make(map[string]chan *UsageFlowSocketResponse),
	}

	// Set pong handler to extend read deadline on pong
	conn.SetPongHandler(func(string) error {
		// Extend read deadline when pong is received
		conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	// Set initial read deadline
	conn.SetReadDeadline(time.Now().Add(pongWait))

	// A server close frame only marks the connection down and echoes the close (as the
	// default handler does). ReadMessage then returns an error and handleMessages owns the
	// reconnect — scheduling one here too used to start a second reconnect that tore down
	// the freshly redialed connection, looping forever.
	conn.SetCloseHandler(func(code int, text string) error {
		pooledConn.mu.Lock()
		pooledConn.connected = false
		pooledConn.mu.Unlock()
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(writeWait))
		return nil
	})

	// Start message handler goroutine
	go m.handleMessages(pooledConn)

	// Start ping goroutine
	go m.pingConnection(pooledConn)

	return pooledConn, nil
}

// handleMessages processes incoming messages for a connection
func (m *UsageFlowSocketManager) handleMessages(conn *PooledConnection) {
	defer func() {
		conn.mu.Lock()
		conn.connected = false
		// Clear all pending handlers on disconnect
		for id := range conn.messageHandlers {
			delete(conn.messageHandlers, id)
		}
		if conn.ws != nil {
			conn.ws.Close()
		}
		conn.mu.Unlock()

		// Read failed (server restart, network issue, missed pongs, ...): redial this slot.
		m.scheduleReconnect(conn.index, conn)
	}()

	for {
		conn.mu.RLock()
		if !conn.connected || conn.ws == nil {
			conn.mu.RUnlock()
			return
		}
		ws := conn.ws
		conn.mu.RUnlock()

		// Any read error (pong timeout, close frame, network failure) ends this connection;
		// the deferred block above schedules the reconnect.
		_, message, err := ws.ReadMessage()
		if err != nil {
			return
		}

		// Extend read deadline after successful read (connection is alive)
		ws.SetReadDeadline(time.Now().Add(pongWait))

		var response UsageFlowSocketResponse
		if err := json.Unmarshal(message, &response); err != nil {
			continue
		}

		// Find matching handler
		conn.mu.Lock()
		var handler chan *UsageFlowSocketResponse
		var handlerID string

		// Check by ID or ReplyTo
		if response.ID != "" {
			handler = conn.messageHandlers[response.ID]
			handlerID = response.ID
		} else if response.ReplyTo != "" {
			handler = conn.messageHandlers[response.ReplyTo]
			handlerID = response.ReplyTo
		}

		if handler != nil {
			delete(conn.messageHandlers, handlerID)
		}
		conn.mu.Unlock()

		if handler != nil {
			select {
			case handler <- &response:
			default:
			}
		}
	}
}

// slotLocked returns the pooled connection for index, or nil. Caller holds m.mu.
func (m *UsageFlowSocketManager) slotLocked(index int) *PooledConnection {
	for _, conn := range m.connections {
		if conn.index == index {
			return conn
		}
	}
	return nil
}

// scheduleReconnect starts the reconnect loop for a pool slot unless one is already running
// or the manager is closed. from is the connection that reported the disconnect; if the slot
// already holds a different connection, the signal is stale (that connection was replaced)
// and is ignored. from == nil means "make sure this slot is up" (watchdog, failed dial).
func (m *UsageFlowSocketManager) scheduleReconnect(index int, from *PooledConnection) {
	if m.apiKey == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.reconnecting[index] {
		return
	}
	if from != nil && m.slotLocked(index) != from {
		return
	}
	if m.reconnecting == nil {
		m.reconnecting = make(map[int]bool)
	}
	m.reconnecting[index] = true
	go m.reconnectLoop(index)
}

// reconnectLoop redials a slot with capped exponential backoff and jitter until it succeeds
// or the manager is closed. It never gives up.
func (m *UsageFlowSocketManager) reconnectLoop(index int) {
	defer func() {
		m.mu.Lock()
		delete(m.reconnecting, index)
		m.mu.Unlock()
	}()

	base, maxBackoff := m.baseDelay, m.maxBackoff
	if base <= 0 {
		base = reconnectDelay
	}
	if maxBackoff < base {
		maxBackoff = maxReconnectBackoff
	}

	delay := base
	for {
		// Up to +20% jitter so a fleet of clients doesn't redial a restarted server in lockstep.
		wait := delay + time.Duration(mrand.Int64N(int64(delay)/5+1))
		select {
		case <-m.stop():
			return
		case <-time.After(wait):
		}
		if m.reconnectOnce(index) {
			return
		}
		delay *= 2
		if delay > maxBackoff {
			delay = maxBackoff
		}
	}
}

// reconnectOnce replaces the slot's connection with a freshly dialed one. It reports true
// when the slot no longer needs a reconnect (dialed successfully, or the manager closed).
func (m *UsageFlowSocketManager) reconnectOnce(index int) bool {
	m.connectionMutex.Lock()
	defer m.connectionMutex.Unlock()

	if m.isClosed() {
		return true
	}

	m.mu.RLock()
	existingConn := m.slotLocked(index)
	m.mu.RUnlock()

	if existingConn != nil {
		existingConn.mu.Lock()
		if existingConn.ws != nil {
			existingConn.ws.Close()
		}
		existingConn.connected = false
		// Clear all pending handlers
		for id := range existingConn.messageHandlers {
			delete(existingConn.messageHandlers, id)
		}
		existingConn.mu.Unlock()
	}

	newConn, err := m.createConnection(index)
	if err != nil {
		return false
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		newConn.mu.Lock()
		newConn.connected = false
		newConn.ws.Close()
		newConn.mu.Unlock()
		return true
	}
	// Replace or add the connection
	found := false
	for i, conn := range m.connections {
		if conn.index == index {
			m.connections[i] = newConn
			found = true
			break
		}
	}
	if !found {
		m.connections = append(m.connections, newConn)
	}
	return true
}

// ensureConnecting schedules a reconnect for every pool slot that is not connected.
func (m *UsageFlowSocketManager) ensureConnecting() {
	for i := 0; i < m.poolSize; i++ {
		m.mu.RLock()
		conn := m.slotLocked(i)
		healthy := false
		if conn != nil {
			conn.mu.RLock()
			healthy = conn.connected
			conn.mu.RUnlock()
		}
		m.mu.RUnlock()
		if !healthy {
			m.scheduleReconnect(i, nil)
		}
	}
}

// watchdog periodically re-arms reconnects for any slot that is down, so a disconnect that
// slipped past the event-driven path can never leave the pool dead for good.
func (m *UsageFlowSocketManager) watchdog() {
	every := m.watchEvery
	if every <= 0 {
		every = watchdogPeriod
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop():
			return
		case <-ticker.C:
			m.ensureConnecting()
		}
	}
}

func (m *UsageFlowSocketManager) stop() <-chan struct{} {
	m.stopOnce.Do(func() {
		if m.stopCh == nil {
			m.stopCh = make(chan struct{})
		}
	})
	return m.stopCh
}

func (m *UsageFlowSocketManager) isClosed() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.closed
}

// pingConnection sends periodic ping messages to keep the connection alive.
// Writes must hold conn.mu — gorilla/websocket forbids concurrent writers.
func (m *UsageFlowSocketManager) pingConnection(conn *PooledConnection) {
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()

	for range ticker.C {
		conn.mu.Lock()
		if !conn.connected || conn.ws == nil {
			conn.mu.Unlock()
			return
		}
		conn.ws.SetWriteDeadline(time.Now().Add(writeWait))
		err := conn.ws.WriteMessage(websocket.PingMessage, nil)
		if err != nil {
			// Closing wakes the reader immediately, which schedules the reconnect, instead of
			// leaving a half-dead connection until the read deadline expires.
			conn.connected = false
			conn.ws.Close()
			conn.mu.Unlock()
			return
		}
		conn.mu.Unlock()
	}
}

// getConnection returns the least-busy connected connection
func (m *UsageFlowSocketManager) getConnection() *PooledConnection {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if len(m.connections) == 0 {
		return nil
	}

	// Filter to only connected connections
	connected := make([]*PooledConnection, 0)
	for _, conn := range m.connections {
		conn.mu.Lock()
		if conn.connected {
			connected = append(connected, conn)
		}
		conn.mu.Unlock()
	}

	if len(connected) == 0 {
		return nil
	}

	// Use least-busy connection strategy
	selected := connected[0]
	for _, conn := range connected {
		conn.mu.Lock()
		if conn.pendingRequests < selected.pendingRequests {
			selected = conn
		}
		conn.mu.Unlock()
	}

	// If all connections have the same load, use round-robin for better distribution
	sameLoad := true
	for _, conn := range connected {
		conn.mu.Lock()
		if conn.pendingRequests != selected.pendingRequests {
			sameLoad = false
		}
		conn.mu.Unlock()
		if !sameLoad {
			break
		}
	}

	if sameLoad && len(connected) > 1 {
		m.currentIndex = (m.currentIndex + 1) % len(connected)
		selected = connected[m.currentIndex]
	}

	return selected
}

// SendAsync sends a message and waits for a response
func (m *UsageFlowSocketManager) SendAsync(payload *UsageFlowSocketMessage) (*UsageFlowSocketResponse, error) {
	conn := m.getConnection()
	if conn == nil {
		// No live connection: make sure every dead slot is redialing (no-op when already).
		m.ensureConnecting()
		return nil, errors.New("WebSocket not connected")
	}

	return m.asyncSend(payload, conn)
}

// Send sends a message without waiting for a response
func (m *UsageFlowSocketManager) Send(payload *UsageFlowSocketMessage) error {
	conn := m.getConnection()
	if conn == nil {
		m.ensureConnecting()
		return errors.New("WebSocket not connected")
	}

	conn.mu.Lock()
	defer conn.mu.Unlock()

	if !conn.connected || conn.ws == nil {
		return errors.New("WebSocket not connected")
	}

	messageBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal message: %w", err)
	}

	// Every write sets its own deadline: the ping loop's deadline expires after writeWait,
	// and a stale one makes writes fail with "i/o timeout" until the next ping.
	conn.ws.SetWriteDeadline(time.Now().Add(writeWait))
	return conn.ws.WriteMessage(websocket.TextMessage, messageBytes)
}

// asyncSend sends a message and waits for a response with timeout
func (m *UsageFlowSocketManager) asyncSend(payload *UsageFlowSocketMessage, conn *PooledConnection) (*UsageFlowSocketResponse, error) {
	conn.mu.Lock()
	if !conn.connected || conn.ws == nil {
		conn.mu.Unlock()
		return nil, errors.New("WebSocket not connected")
	}
	conn.mu.Unlock()

	// Generate unique ID
	id, err := generateID()
	if err != nil {
		return nil, fmt.Errorf("failed to generate ID: %w", err)
	}

	// Create message with ID
	message := &UsageFlowSocketMessage{
		Type:    payload.Type,
		Payload: payload.Payload,
		ID:      id,
	}

	messageBytes, err := json.Marshal(message)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal message: %w", err)
	}

	// Create response channel
	responseChan := make(chan *UsageFlowSocketResponse, 1)

	conn.mu.Lock()
	conn.pendingRequests++
	conn.messageHandlers[id] = responseChan
	conn.mu.Unlock()

	// Cleanup function
	cleanup := func() {
		conn.mu.Lock()
		conn.pendingRequests--
		delete(conn.messageHandlers, id)
		conn.mu.Unlock()
	}

	// Send message
	conn.mu.Lock()
	conn.ws.SetWriteDeadline(time.Now().Add(writeWait))
	err = conn.ws.WriteMessage(websocket.TextMessage, messageBytes)
	conn.mu.Unlock()

	if err != nil {
		cleanup()
		return nil, fmt.Errorf("failed to send message: %w", err)
	}

	// Wait for response with timeout
	select {
	case response := <-responseChan:
		cleanup()
		return response, nil
	case <-time.After(requestTimeout):
		cleanup()

		return nil, errors.New("WebSocket request timeout")
	}
}

// generateID generates a unique ID for message correlation
func generateID() (string, error) {
	// Generate random bytes
	randomBytes := make([]byte, 8)
	if _, err := rand.Read(randomBytes); err != nil {
		return "", err
	}

	// Encode to base64
	randomPart := base64.URLEncoding.EncodeToString(randomBytes)

	// Add timestamp
	timestamp := time.Now().UnixNano()

	// Generate random number for additional uniqueness
	bigInt, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}

	return fmt.Sprintf("%s_%d_%d", randomPart, timestamp, bigInt.Int64()), nil
}

// IsConnected returns whether at least one connection is active
func (m *UsageFlowSocketManager) IsConnected() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()

	for _, conn := range m.connections {
		conn.mu.Lock()
		if conn.connected {
			conn.mu.Unlock()
			return true
		}
		conn.mu.Unlock()
	}
	return false
}

// Close closes all WebSocket connections and stops reconnecting. A closed manager stays closed.
func (m *UsageFlowSocketManager) Close() {
	m.stop() // ensure stopCh exists
	m.closeOnce.Do(func() { close(m.stopCh) })

	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true

	for _, conn := range m.connections {
		conn.mu.Lock()
		if conn.ws != nil {
			conn.ws.Close()
		}
		conn.connected = false
		conn.mu.Unlock()
	}
	m.connections = make([]*PooledConnection, 0)
}

// Destroy cleans up all resources
func (m *UsageFlowSocketManager) Destroy() {
	m.Close()
}
