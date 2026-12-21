package hass

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goccy/go-json"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog/log"

	"github.com/jkaflik/hass2ch/internal/metrics"
)

const (
	authTimeout       = 30 * time.Second
	healthGracePeriod = 90 * time.Second
)

// Client is a websocket API client for Home Assistant
type Client struct {
	Host  string
	Token string

	receiveCtx         context.Context
	receiveCancel      context.CancelFunc
	activeReceiversNum int
	activeReceivers    map[int]chan interface{}
	activeReceiversMtx sync.Mutex

	connMu                       sync.Mutex
	conn                         *websocket.Conn
	isAuthenticated              atomic.Bool
	closed                       atomic.Bool
	lastConnectedAt              atomic.Int64
	receiverBufferSize           int
	subscribeEventsResultTimeout time.Duration

	// Reconnection settings
	reconnectMu            sync.Mutex
	isReconnecting         bool
	reconnectPending       bool
	authCh                 chan error
	subscriptions          []subscriptionInfo
	reconnectInterval      time.Duration
	maxReconnectInterval   time.Duration
	reconnectBackoffFactor float64
}

type subscriptionInfo struct {
	ctx        context.Context
	eventType  EventType
	outputChan chan *EventMessage // The channel returned to the caller
}

func (c *Client) WaitAuthenticated(ctx context.Context) error {
	c.reconnectMu.Lock()
	authCh := c.authCh
	c.reconnectMu.Unlock()

	if authCh == nil {
		return fmt.Errorf("not connected to Home Assistant")
	}

	timer := time.NewTimer(authTimeout)
	defer timer.Stop()

	select {
	case err := <-authCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return fmt.Errorf("timeout waiting for Home Assistant authentication")
	}
}

// IsConnected reports whether the client currently has an authenticated Home Assistant connection.
func (c *Client) IsConnected() bool {
	return c.isAuthenticated.Load()
}

// IsHealthy reports whether the client is connected, or disconnected only briefly
// (so short Home Assistant restarts do not immediately mark the pod unhealthy).
func (c *Client) IsHealthy() bool {
	if c.isAuthenticated.Load() {
		return true
	}
	last := c.lastConnectedAt.Load()
	return last > 0 && time.Since(time.Unix(0, last)) < healthGracePeriod
}

func (c *Client) getConn() *websocket.Conn {
	c.connMu.Lock()
	defer c.connMu.Unlock()
	return c.conn
}

func (c *Client) setConn(conn *websocket.Conn) {
	c.connMu.Lock()
	c.conn = conn
	c.connMu.Unlock()
}

// takeConn clears and returns the current connection if it matches expected (or any when expected == nil).
func (c *Client) takeConn(expected *websocket.Conn) *websocket.Conn {
	c.connMu.Lock()
	defer c.connMu.Unlock()
	if c.conn == nil || (expected != nil && c.conn != expected) {
		return nil
	}
	conn := c.conn
	c.conn = nil
	return conn
}

func (c *Client) signalAuth(err error) {
	c.reconnectMu.Lock()
	authCh := c.authCh
	c.reconnectMu.Unlock()
	if authCh == nil {
		return
	}
	select {
	case authCh <- err:
	default:
	}
}

func (c *Client) reconnecting() bool {
	c.reconnectMu.Lock()
	defer c.reconnectMu.Unlock()
	return c.isReconnecting
}

// WithReconnectConfig sets the reconnection configuration for the client
func WithReconnectConfig(initialInterval, maxInterval time.Duration, backoffFactor float64) func(*Client) {
	return func(c *Client) {
		c.reconnectInterval = initialInterval
		c.maxReconnectInterval = maxInterval
		c.reconnectBackoffFactor = backoffFactor
	}
}

// NewClient creates a new Home Assistant client with the given host and token.
// The client supports automatic reconnection with configurable backoff.
//
// It maintains subscriptions across reconnects, ensuring that event channels
// remain valid even if the underlying WebSocket connection is lost and re-established.
func NewClient(host, token string, opts ...func(*Client)) *Client {
	c := &Client{
		Host:                   host,
		Token:                  token,
		reconnectInterval:      1 * time.Second,
		maxReconnectInterval:   30 * time.Second,
		reconnectBackoffFactor: 1.5,
	}

	for _, opt := range opts {
		opt(c)
	}

	return c
}

// Connect establishes a connection to the Home Assistant WebSocket API
func (c *Client) Connect(ctx context.Context) error {
	url := fmt.Sprintf("%s/api/websocket", c.Host)

	log.Info().Str("url", url).Msg("Connecting to Home Assistant")

	//nolint:bodyclose // see Clent.Close
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, url, http.Header{
		"User-Agent": []string{"hass2ch"},
	})

	if err != nil {
		log.Error().Err(err).Str("url", url).Msg("Failed to connect to Home Assistant")
		return err
	}

	c.setConn(conn)
	c.isAuthenticated.Store(false)
	c.closed.Store(false)
	metrics.HassConnectionStatus.Set(0)

	receiveCtx, receiveCancel := context.WithCancel(context.Background())
	c.connMu.Lock()
	c.receiveCtx = receiveCtx
	c.receiveCancel = receiveCancel
	c.connMu.Unlock()

	c.reconnectMu.Lock()
	c.authCh = make(chan error, 1)
	c.reconnectMu.Unlock()

	go c.receive(receiveCtx, conn)

	return nil
}

const (
	subscribeEventsResultDefaultTimeout = time.Second * 5
)

type SubscribeEventsOption func(message *SubscribeEventsMessage)

func SubscribeEventsWithEventType(eventType EventType) SubscribeEventsOption {
	return func(message *SubscribeEventsMessage) {
		message.EventType = eventType
	}
}

// SubscribeEvents subscribes to Home Assistant events and returns a channel that will receive the events.
// The returned channel remains valid across connection failures and reconnections, ensuring uninterrupted
// event delivery. The subscription is automatically restored if the connection is lost and re-established.
func (c *Client) SubscribeEvents(ctx context.Context, opts ...SubscribeEventsOption) (chan *EventMessage, error) {
	// Create subscription command
	cmd := SubscribeEventsMessage{
		BaseMessage: BaseMessage{
			Type: MessageTypeSubscribeEvents,
		},
	}

	for _, opt := range opts {
		opt(&cmd)
	}

	// Create the stable output channel that will be returned to the caller
	// This channel will persist across reconnections
	outputChan := make(chan *EventMessage, 100) // Buffer to prevent blocking during reconnection

	// Store subscription info for reconnection
	c.reconnectMu.Lock()
	subscription := subscriptionInfo{
		ctx:        ctx,
		eventType:  cmd.EventType,
		outputChan: outputChan,
	}
	c.subscriptions = append(c.subscriptions, subscription)
	c.reconnectMu.Unlock()

	// Start the initial subscription
	if err := c.startSubscription(ctx, cmd.EventType, outputChan); err != nil {
		// Remove this subscription from our list since it failed
		c.reconnectMu.Lock()
		for i, sub := range c.subscriptions {
			if sub.outputChan == outputChan {
				c.subscriptions = append(c.subscriptions[:i], c.subscriptions[i+1:]...)
				break
			}
		}
		c.reconnectMu.Unlock()

		close(outputChan)
		return nil, err
	}

	return outputChan, nil
}

// startSubscription initiates a subscription to Home Assistant events
// and forwards events to the provided output channel
func (c *Client) startSubscription(ctx context.Context, eventType EventType, outputChan chan *EventMessage) error {
	c.activeReceiversMtx.Lock()
	c.activeReceiversNum++
	receiverNum := c.activeReceiversNum

	// Create subscription command
	cmd := SubscribeEventsMessage{
		BaseMessage: BaseMessage{
			ID:   receiverNum,
			Type: MessageTypeSubscribeEvents,
		},
		EventType: eventType,
	}

	payload, err := json.Marshal(cmd)
	if err != nil {
		c.activeReceiversMtx.Unlock()
		return fmt.Errorf("failed to marshal subscribe events message: %w", err)
	}

	conn := c.getConn()
	if conn == nil {
		c.activeReceiversMtx.Unlock()
		return fmt.Errorf("not connected to Home Assistant")
	}

	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		c.activeReceiversMtx.Unlock()
		return fmt.Errorf("failed to send subscribe events message to Home Assistant: %w", err)
	}

	if c.activeReceivers == nil {
		bufferSize := 1
		if c.receiverBufferSize > 0 {
			bufferSize = c.receiverBufferSize
		}
		c.activeReceivers = make(map[int]chan interface{}, bufferSize)
	}

	// Create a channel to receive all message types
	resultChan := make(chan interface{}, 64)
	c.activeReceivers[receiverNum] = resultChan
	c.activeReceiversMtx.Unlock()

	// Create a timeout context for waiting for the subscription result
	resultTimeout := subscribeEventsResultDefaultTimeout
	if c.subscribeEventsResultTimeout > 0 {
		resultTimeout = c.subscribeEventsResultTimeout
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, resultTimeout)
	defer cancel()

	// Wait for the subscription result
	select {
	case <-timeoutCtx.Done():
		c.closeReceiver(receiverNum)
		return fmt.Errorf("timeout waiting for Home Assistant to acknowledge subscription")
	case msg := <-resultChan:
		// Check if the message is a result message
		result, ok := msg.(ResultMessage)
		if !ok {
			c.closeReceiver(receiverNum)
			log.Error().Interface("message", msg).Msg("Unexpected message type received waiting for a result")
			return fmt.Errorf("unexpected message type received waiting for a result")
		}

		// Check if the subscription was successful
		if !result.Success {
			c.closeReceiver(receiverNum)
			log.Error().
				Str("code", result.Error.Code).
				Str("message", result.Error.Message).
				Msg("Subscription failed")

			return fmt.Errorf("subscription failed: %s: %s", result.Error.Code, result.Error.Message)
		}

		log.Info().
			Int("id", receiverNum).
			Str("event_type", string(cmd.EventType)).
			Msg("Subscribed to events")
	}

	// Start a goroutine to forward events to the output channel
	go func() {
		for {
			select {
			case <-ctx.Done():
				c.closeReceiver(receiverNum)
				return
			case msg, ok := <-resultChan:
				if !ok {
					log.Warn().
						Int("id", receiverNum).
						Str("event_type", string(cmd.EventType)).
						Msg("Event channel closed, connection lost")
					return // Will be reconnected by reconnect routine
				}

				// Only forward event messages to the output channel
				if eventMsg, ok := msg.(*EventMessage); ok {
					log.Debug().
						Str("event_type", string(eventMsg.Event.EventType)).
						Str("entity_id", eventMsg.Event.Data.EntityID).
						Msg("Received event")

					select {
					case outputChan <- eventMsg:
						// Successfully sent the event
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()

	return nil
}

// GetStates gets all states from Home Assistant
func (c *Client) GetStates(ctx context.Context) ([]State, error) {
	c.activeReceiversMtx.Lock()
	c.activeReceiversNum++
	receiverNum := c.activeReceiversNum

	// Create get states command
	cmd := BaseMessage{
		ID:   receiverNum,
		Type: "get_states",
	}

	payload, err := json.Marshal(cmd)
	if err != nil {
		c.activeReceiversMtx.Unlock()
		return nil, fmt.Errorf("failed to marshal get states message: %w", err)
	}

	conn := c.getConn()
	if conn == nil {
		c.activeReceiversMtx.Unlock()
		return nil, fmt.Errorf("not connected to Home Assistant")
	}

	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		c.activeReceiversMtx.Unlock()
		return nil, fmt.Errorf("failed to send get states message to Home Assistant: %w", err)
	}

	if c.activeReceivers == nil {
		bufferSize := 1
		if c.receiverBufferSize > 0 {
			bufferSize = c.receiverBufferSize
		}
		c.activeReceivers = make(map[int]chan interface{}, bufferSize)
	}

	// Create a channel to receive the result
	resultChan := make(chan interface{}, 1)
	c.activeReceivers[receiverNum] = resultChan
	c.activeReceiversMtx.Unlock()

	// Create a timeout context for waiting for the get states result
	resultTimeout := subscribeEventsResultDefaultTimeout
	if c.subscribeEventsResultTimeout > 0 {
		resultTimeout = c.subscribeEventsResultTimeout
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, resultTimeout)
	defer cancel()

	// Wait for the get states result
	select {
	case <-timeoutCtx.Done():
		c.closeReceiver(receiverNum)
		return nil, fmt.Errorf("timeout waiting for Home Assistant to acknowledge get states")
	case msg := <-resultChan:
		// Check if the message is a result message
		result, ok := msg.(ResultMessage)
		if !ok {
			c.closeReceiver(receiverNum)
			log.Error().Interface("message", msg).Msg("Unexpected message type received waiting for a result")
			return nil, fmt.Errorf("unexpected message type received waiting for a result")
		}

		// Check if the get states was successful
		if !result.Success {
			c.closeReceiver(receiverNum)
			log.Error().
				Str("code", result.Error.Code).
				Str("message", result.Error.Message).
				Msg("Get states failed")

			return nil, fmt.Errorf("get states failed: %s: %s", result.Error.Code, result.Error.Message)
		}

		log.Info().Int("id", receiverNum).Msg("Received states")

		// Parse the result as a list of states
		var states []State
		if err := json.Unmarshal(result.Result, &states); err != nil {
			return nil, fmt.Errorf("failed to parse states: %w", err)
		}

		return states, nil
	}
}

func (c *Client) closeReceiver(receiverNum int) {
	c.activeReceiversMtx.Lock()
	defer c.activeReceiversMtx.Unlock()
	if ch, ok := c.activeReceivers[receiverNum]; ok {
		close(ch)
		delete(c.activeReceivers, receiverNum)
	}
}

// reconnect handles reconnection to Home Assistant with exponential backoff
func (c *Client) reconnect(ctx context.Context) {
	if c.closed.Load() {
		return
	}

	c.reconnectMu.Lock()
	if c.isReconnecting {
		// A connection closed while a previous reconnection is still in progress.
		// Make sure the reconnect loop runs again once the current attempt completes.
		c.reconnectPending = true
		c.reconnectMu.Unlock()
		return
	}
	c.isReconnecting = true
	c.reconnectPending = false
	c.reconnectMu.Unlock()

	go func() {
		for {
			c.reconnectOnce(ctx)

			c.reconnectMu.Lock()
			if c.reconnectPending {
				c.reconnectPending = false
				c.reconnectMu.Unlock()
				continue
			}
			c.isReconnecting = false
			c.reconnectMu.Unlock()
			return
		}
	}()
}

func (c *Client) reconnectOnce(ctx context.Context) {
	if c.closed.Load() {
		return
	}

	// Close the current connection gracefully
	if oldConn := c.takeConn(nil); oldConn != nil {
		_ = oldConn.Close()
	}

	// Make a copy of subscriptions to restore after reconnection
	c.reconnectMu.Lock()
	subscriptions := make([]subscriptionInfo, len(c.subscriptions))
	copy(subscriptions, c.subscriptions)
	c.reconnectMu.Unlock()

	// Attempt to reconnect with exponential backoff
	interval := c.reconnectInterval
	for {
		if c.closed.Load() {
			return
		}

		select {
		case <-ctx.Done():
			log.Info().Msg("Context canceled, stopping reconnection attempts")
			return
		default:
			log.Info().Dur("interval", interval).Msg("Attempting to reconnect to Home Assistant")
			metrics.HassReconnectTotal.Inc()

			err := c.Connect(ctx)
			if err == nil {
				// Wait for authentication
				err = c.WaitAuthenticated(ctx)
			}

			if err != nil {
				log.Error().Err(err).Dur("interval", interval).Msg("Failed to reconnect to Home Assistant")

				// Drop the failed connection, if any, without letting its receive loop trigger another reconnect.
				if failedConn := c.takeConn(nil); failedConn != nil {
					_ = failedConn.Close()
				}
			} else {
				log.Info().Msg("Successfully reconnected to Home Assistant")

				// Restore subscriptions using the same output channels
				for _, sub := range subscriptions {
					log.Info().
						Str("event_type", string(sub.eventType)).
						Msg("Restoring subscription after reconnection")

					if err := c.startSubscription(sub.ctx, sub.eventType, sub.outputChan); err != nil {
						log.Error().
							Err(err).
							Str("event_type", string(sub.eventType)).
							Msg("Failed to restore subscription after reconnection")
					} else {
						log.Info().
							Str("event_type", string(sub.eventType)).
							Msg("Successfully restored subscription after reconnection")
					}
				}

				return
			}

			// Wait and increase backoff interval
			time.Sleep(interval)
			interval = time.Duration(float64(interval) * c.reconnectBackoffFactor)
			if interval > c.maxReconnectInterval {
				interval = c.maxReconnectInterval
			}
		}
	}
}

func (c *Client) receive(ctx context.Context, conn *websocket.Conn) {
	for {
		select {
		case <-ctx.Done():
			log.Debug().Msg("Closing Home Assistant websocket receive message loop")
			return
		default:
			_, payload, err := conn.ReadMessage()
			if err != nil {
				wasAuthenticated := c.isAuthenticated.Swap(false)
				metrics.HassConnectionStatus.Set(0)

				if c.closed.Load() {
					return
				}

				// Ignore errors from connections that were already replaced or closed intentionally.
				if c.takeConn(conn) == nil {
					return
				}

				if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					log.Info().Msg("Home Assistant websocket connection closed")
				} else {
					log.Warn().Err(err).Msg("Home Assistant websocket connection error")
				}

				c.signalAuth(fmt.Errorf("connection closed before authentication: %w", err))

				// If this failed during an authentication attempt owned by the reconnect loop,
				// let that loop retry with backoff instead of scheduling a duplicate reconnect.
				if !wasAuthenticated && c.reconnecting() {
					return
				}

				// Try to reconnect when connection is closed
				c.reconnect(context.Background())
				return
			}

			// Parse the message
			msg, err := UnmarshalMessage(payload)
			if err != nil {
				log.Error().Err(err).Msg("Failed to parse message from Home Assistant")
				continue
			}

			// Handle different message types
			switch m := msg.(type) {
			case AuthRequiredMessage:
				c.authenticate(conn)
			case AuthOKMessage:
				c.isAuthenticated.Store(true)
				c.lastConnectedAt.Store(time.Now().UnixNano())
				metrics.HassConnectionStatus.Set(1)
				c.signalAuth(nil)
				log.Info().Str("version", m.Version).Msg("Authenticated with Home Assistant")
			case AuthInvalidMessage:
				c.isAuthenticated.Store(false)
				metrics.HassConnectionStatus.Set(0)
				c.signalAuth(fmt.Errorf("authentication failed: %s", m.Message))
				log.Error().Str("message", m.Message).Msg("Failed to authenticate with Home Assistant")
			case *EventMessage, ResultMessage:
				c.handleMessage(m)
			default:
				log.Debug().Interface("message", msg).Msg("Received unhandled message type from Home Assistant")
			}
		}
	}
}

func (c *Client) handleMessage(msg interface{}) {
	// Get the message ID
	var id int
	switch m := msg.(type) {
	case *EventMessage:
		id = m.ID
	case ResultMessage:
		id = m.ID
	default:
		log.Warn().Interface("message", msg).Msg("Cannot determine ID of message")
		return
	}

	if id == 0 {
		log.Warn().Msg("Received message from Home Assistant without an ID")
		return
	}

	c.activeReceiversMtx.Lock()
	receiver := c.activeReceivers[id]
	c.activeReceiversMtx.Unlock()

	if receiver == nil {
		log.Warn().Int("id", id).Interface("message", msg).Msg("Received message from Home Assistant with an unknown ID")
		return
	}

	// Never block the websocket receive loop on a slow consumer; drop the message
	// instead so connection close events are still processed.
	select {
	case receiver <- msg:
	default:
		log.Warn().Int("id", id).Str("type", fmt.Sprintf("%T", msg)).Msg("Dropping message from Home Assistant: receiver is not keeping up")
	}
}

func (c *Client) Close() error {
	log.Info().Msg("Closing Home Assistant websocket connection")

	c.closed.Store(true)

	// Cancel the receive context to stop the message loop
	c.connMu.Lock()
	receiveCancel := c.receiveCancel
	c.connMu.Unlock()
	if receiveCancel != nil {
		receiveCancel()
	}

	// Close all subscription output channels
	c.reconnectMu.Lock()
	for _, sub := range c.subscriptions {
		close(sub.outputChan)
	}
	c.subscriptions = nil
	c.reconnectMu.Unlock()

	c.isAuthenticated.Store(false)
	metrics.HassConnectionStatus.Set(0)

	// Close the WebSocket connection
	if conn := c.takeConn(nil); conn != nil {
		return conn.Close()
	}

	return nil
}

func (c *Client) authenticate(conn *websocket.Conn) {
	if c.isAuthenticated.Load() {
		log.Warn().Msg("Received auth_required message from Home Assistant while already authenticated")
	}

	log.Info().Msg("Authenticating with Home Assistant")

	// Create authentication message
	authMsg := AuthMessage{
		BaseMessage: BaseMessage{
			Type: MessageTypeAuth,
		},
		AccessToken: c.Token,
	}

	payload, err := json.Marshal(authMsg)
	if err != nil {
		log.Err(err).Msg("Failed to marshal auth message")
		return
	}

	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		log.Err(err).Msg("Failed to send auth message to Home Assistant")
		c.signalAuth(fmt.Errorf("failed to send auth message: %w", err))
		return
	}
}
