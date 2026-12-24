package main

import (
	"crypto/sha256"
	// "crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

type JsonRpcRequest struct {
	JsonRPC string      `json:"jsonrpc"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params"`
	ID      string      `json:"id"`
}

type JsonRpcResponse struct {
	JsonRPC string      `json:"jsonrpc"`
	Result  string      `json:"result"`
	ID      interface{} `json:"id"`
}

// how long connecting can take, the handshake included, before the client tries again
var connectTimeout = 30 * time.Second

// how long nothing can arrive from the server, which sends a heartbeat every 30 seconds, before reconnecting
var heartbeatTimeout = 31 * time.Second

// how long after the last heartbeat reply to send another one, without a heartbeat to answer
// the server closes a connection that has not replied by the time its next heartbeat is due, but its heartbeats
// wait behind the events that it sent before them, and the client cannot see that they do
var replyInterval = 10 * time.Second

// how long a subscribe request can go without an answer before the client reconnects
var subscribeTimeout = 30 * time.Second

// reconnecting restores event types that the server stopped sending while access to them was lost
// subscribing again on the same connection would not end a replay under way, whose events would then arrive twice
var reconnectInterval = time.Hour

// how long to wait after a 401
// the server refused the API key, but can accept it again, for example once its owner is active again
// older servers also answer 401 when they could not read the key
var unauthorizedDelay = 5 * time.Minute

// the wait after a failure, which doubles with each further one
const reconnectDelay = time.Second
const maxReconnectDelay = time.Minute

// how long before the latest event of a type its replay starts, because an event with an earlier
// timestamp can be published after it
const replayOverlap = 10 * time.Minute

// the most events to remember of each type, apart from those that a replay would include
const maxHandledEvents = 1000

// the most events to hold in memory that wait to be handled
const maxQueuedEvents = 1000

const timestampFormat = "2006-01-02T15:04:05.000Z"

type Event struct {
	method string
	params map[string]interface{}
	hash   string
	// zero when the event has no valid timestamp
	timestamp time.Time
}

type HandledEvent struct {
	hash      string
	timestamp time.Time
}

type Replay struct {
	// where the replay starts on the next subscribe
	from time.Time
	// the last events handled, oldest first, because a replay includes events already handled
	handled []HandledEvent
}

type Failure struct {
	hash      string
	eventType string
	timestamp time.Time
	count     int
}

// An event is handled on a goroutine of its own, and only one at a time. That goroutine owns the variables
// below while it runs. Otherwise they belong to the goroutine of main().

// the replay of each event type
// one position for all types would lose events of a type that the server stops sending for a time
var replays map[string]*Replay

// whether .replay_timestamp holds the replay of every event type
var replaysStored bool

// failures of each event since it last succeeded, with the last to fail at the end
// counted for each, because events of two types that both fail take turns
var failures []Failure

// the events that still waited to be handled when the last one started
// one that arrives later is not in the stored position until the next event starts: a client that is killed
// before then can lose it when it was published very late, as it would had the event arrived after that
var waiting []Event

// connections in a row that failed, or ended before every subscribe request had an answer
// not those that ended because too many events waited
var failedConnections int

// the tests replace this
var handler = notification

func notification(method string, params map[string]interface{}) error {
	fmt.Println("method:", method)
	fmt.Println("params:")
	b, _ := json.MarshalIndent(params, "", "  ")
	fmt.Println(string(b))

	/* ENTER YOUR INTEGRATION CODE HERE */
	/* method contains the event type e.g. vulnerability-created */
	/* params contains the event body e.g. JSON object with timestamp & vulnerability details */
	/* set a timeout on network calls: no other event is handled, and the client cannot reconnect, until this returns */
	/* return an error when the event could not be handled: the client then reconnects and receives it again */

	return nil
}

func main() {
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)

	go func() {
		<-interrupt
		os.Exit(0)
	}()

	for _, name := range []string{"HOSTNAME", "EVENTS", "X_SSAPI_KEY"} {
		if _, found := os.LookupEnv(name); !found {
			fmt.Printf("Environment variable %s is undefined\n", name)
			os.Exit(1)
		}
	}

	if len(eventTypes()) == 0 {
		fmt.Println("Environment variable EVENTS has no event types")
		os.Exit(1)
	}

	// the stored copy is read only here
	loadReplays()

	for {
		retryAt := connect()
		time.Sleep(time.Until(retryAt))
	}
}

// Returns once the connection has ended and its events are handled, with the time to connect again
func connect() time.Time {
	port, found := os.LookupEnv("PORT")

	if !found {
		port = "443"
	}

	url := fmt.Sprintf("wss://%s:%s/api/ss/events", os.Getenv("HOSTNAME"), port)

	headers := make(http.Header)
	headers.Add("X-SSAPI-KEY", os.Getenv("X_SSAPI_KEY"))

	dialer := &websocket.Dialer{
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: connectTimeout,
	}

	// uncomment the following, and the crypto/tls import, to trust all certificates
	// this is not secure: anyone who can intercept the connection can read the API key
	// dialer.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}

	ws, response, err := dialer.Dial(url, headers)

	if err == nil {
		return newConnection(ws).run()
	}

	fmt.Println(err)
	failedConnections++
	delay := retryDelay(failedConnections)

	if response != nil {
		fmt.Println("The server refused the connection with status", response.StatusCode)

		if response.StatusCode == http.StatusForbidden {
			fmt.Println("Trying again does not help until the cause is fixed - exiting")
			os.Exit(1)
		}

		if response.StatusCode == http.StatusUnauthorized {
			fmt.Println("Check X_SSAPI_KEY - trying again in", unauthorizedDelay)
			delay = unauthorizedDelay
		}
	}

	return time.Now().Add(delay)
}

// Doubles with each failure in a row
func retryDelay(count int) time.Duration {
	delay := reconnectDelay

	for i := 1; i < count && delay < maxReconnectDelay; i++ {
		delay *= 2
	}

	if delay > maxReconnectDelay {
		return maxReconnectDelay
	}

	return delay
}

type Subscription struct {
	events  []string
	from    string
	attempt int
	// drops the connection when there is no answer
	timeout *time.Timer
}

// Only the goroutine of run() uses a connection, apart from closing it, and reading from it in listen()
type Connection struct {
	ws *websocket.Conn
	// subscribe requests without an answer, by their ID
	pending map[string]*Subscription
	// set once every subscribe request was answered, even when some were refused
	answered bool
	// set once the server refused a request that is wrong, which ends the client after the events received
	wrong bool
	// refused subscriptions that are due to be sent again
	retries chan *Subscription
	closed  chan struct{}

	heartbeat *time.Timer
	reconnect *time.Timer
	// when to send a reply without a heartbeat to answer
	reply *time.Timer
}

func newConnection(ws *websocket.Conn) *Connection {
	return &Connection{
		ws:      ws,
		pending: make(map[string]*Subscription),
		retries: make(chan *Subscription),
		closed:  make(chan struct{}),
		// closing the connection ends the read in listen(), and run() then ends too
		heartbeat: time.AfterFunc(heartbeatTimeout, func() {
			fmt.Println("No heartbeat received - closing the connection")
			ws.Close()
		}),
		reconnect: time.AfterFunc(reconnectInterval, func() {
			fmt.Println("Reconnecting to restore events that access was lost to")
			ws.Close()
		}),
		reply: time.NewTimer(replyInterval),
	}
}

func (c *Connection) run() time.Time {
	messages := make(chan map[string]interface{})
	handled := make(chan time.Duration, 1)

	var queue []Event
	var closeError error
	var retryAt time.Time
	open, handling, failed, full, paused := true, false, false, false, false

	wait := func(delay time.Duration) {
		if at := time.Now().Add(delay); at.After(retryAt) {
			retryAt = at
		}
	}

	go func() {
		closeError = c.listen(messages)
		close(messages)
	}()

	c.subscribe()

	// the events already received decide where the next replay starts, so they are handled before this returns
	for open || handling || len(queue) > 0 {
		// no event is handled before every subscribe request is answered, or the connection has ended
		if len(queue) > 0 && !handling && (c.answered || !open) {
			event := queue[0]
			queue = queue[1:]

			// one without a valid timestamp is not replayed, so it is handled now
			if failed && !event.timestamp.IsZero() {
				// it waits for the replay, so that it is handled after the event that failed
				moveBefore(event)
				continue
			}

			handling = true
			waiting = queue

			go func() {
				handled <- handleEvent(event)
			}()
		}

		receiving := messages

		// the server then has to wait, and so do heartbeats: if one is late, the client reconnects once these events
		// are handled, and the rest are replayed
		if len(queue) >= maxQueuedEvents && c.answered {
			receiving = nil
			paused = true

			// an answer can be among the messages not read yet
			for _, subscription := range c.pending {
				subscription.timeout.Stop()
			}
		} else if paused {
			paused = false

			for _, subscription := range c.pending {
				subscription.timeout.Reset(subscribeTimeout)
			}
		}

		select {
		case message, ok := <-receiving:
			if ok {
				event, isEvent := c.receive(message)

				// events handled before do not count towards the limit below: a replay with that many would reach it on
				// every connection, as skipping them does not move the position
				// no event is being handled before the answers, so this can use the replays
				if isEvent && (c.answered || !handledBefore(event)) {
					queue = append(queue, event)

					// the answer comes after these events, which are not handled before it while the connection is open
					if len(queue) == maxQueuedEvents && !c.answered {
						fmt.Println("Too many events before the subscription was answered - reconnecting after handling them")
						full = true
						c.ws.Close()
					}
				}

				continue
			}

			messages = nil
			open = false
			c.close()
			fmt.Println(closeError)

			if handling {
				fmt.Println("Waiting for notification() to finish before reconnecting")
			}

			// a full queue is progress, not a failure
			if c.answered || full {
				wait(reconnectDelay)
			} else {
				failedConnections++
				wait(retryDelay(failedConnections))
			}

		case subscription := <-c.retries:
			c.send(subscription)

		case <-c.reply.C:
			// the server takes a reply with any ID, and this one answers no heartbeat in particular
			c.replyToHeartbeat(nil)

		case delay := <-handled:
			handling = false

			if delay > 0 {
				failed = true
				wait(delay)
				c.ws.Close()
			}
		}
	}

	if websocket.IsCloseError(closeError, websocket.ClosePolicyViolation) {
		fmt.Println("The server closed the connection:", closeError)
		fmt.Println("Trying again does not help until the cause is fixed - exiting")
		os.Exit(1)
	}

	if c.wrong {
		os.Exit(1)
	}

	return retryAt
}

func (c *Connection) close() {
	c.ws.Close()
	close(c.closed)
	c.heartbeat.Stop()
	c.reconnect.Stop()
	c.reply.Stop()

	// no answer can arrive on this connection any more
	for _, subscription := range c.pending {
		subscription.timeout.Stop()
	}
}

func (c *Connection) listen(messages chan<- map[string]interface{}) error {
	for {
		_, reader, err := c.ws.NextReader()

		if err != nil {
			return err
		}

		data, err := io.ReadAll(&messageReader{reader, c.heartbeat})

		if err != nil {
			return err
		}

		var message map[string]interface{}

		if err := json.Unmarshal(data, &message); err != nil {
			fmt.Println(err)
			continue
		}

		messages <- message
	}
}

// Reads a message, and restarts the heartbeat timeout each time a part of it arrives. A heartbeat cannot arrive during
// a large event, or before the events that the server sent ahead of it, which can take longer on a slow link.
type messageReader struct {
	io.Reader
	heartbeat *time.Timer
}

func (r *messageReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)

	if n > 0 {
		r.heartbeat.Reset(heartbeatTimeout)
	}

	return n, err
}

func (c *Connection) replyToHeartbeat(id interface{}) {
	c.reply.Reset(replyInterval)

	c.ws.WriteJSON(JsonRpcResponse{
		JsonRPC: "2.0",
		Result:  time.Now().Format(time.RFC3339),
		ID:      id,
	})
}

// Returns the event when the message is one, and otherwise acts on the message
func (c *Connection) receive(message map[string]interface{}) (Event, bool) {
	if message["jsonrpc"] != "2.0" {
		return Event{}, false
	}

	method, isMethod := message["method"].(string)
	id, hasID := message["id"]

	if isMethod && !hasID {
		params, _ := message["params"].(map[string]interface{})
		return newEvent(method, params), true
	}

	if isMethod {
		if method == "heartbeat" {
			c.replyToHeartbeat(id)
		}

		return Event{}, false
	}

	requestID, _ := id.(string)
	subscription, isPending := c.pending[requestID]

	if !isPending {
		return Event{}, false
	}

	if result, ok := message["result"]; ok {
		fmt.Println("Subscribed to the following events:", result)
	} else if failure, ok := message["error"]; ok {
		fmt.Printf("Subscription request %s failed: %v\n", requestID, failure)

		if !c.retry(subscription, failure) {
			c.wrong = true
			c.ws.Close()
			return Event{}, false
		}
	} else {
		return Event{}, false
	}

	subscription.timeout.Stop()
	delete(c.pending, requestID)

	// a refusal counts as an answer, so that events of the other types do not wait for it
	if len(c.pending) == 0 && !c.answered {
		c.answered = true
		failedConnections = 0
		storeFirstReplays()
	}

	return Event{}, false
}

// Returns whether sending the request again can help
func (c *Connection) retry(subscription *Subscription, failure interface{}) bool {
	details, _ := failure.(map[string]interface{})

	switch details["code"] {
	// an internal error, a server error, and no access to any event, which can all pass
	case -32603.0, -32000.0, -32001.0:
	default:
		fmt.Println("The request is wrong - exiting")
		return false
	}

	delay := retryDelay(subscription.attempt)
	fmt.Println("Trying again in", delay)

	time.AfterFunc(delay, func() {
		select {
		case c.retries <- &Subscription{events: subscription.events, from: subscription.from, attempt: subscription.attempt + 1}:
		case <-c.closed:
		}
	})

	return true
}

// Sends one request for each replay position, with every event type that has it
func (c *Connection) subscribe() {
	// an event that keeps failing can depend on one of another type, so its type gets a request of its own
	// not after one failure, which can be temporary: events that depend on the failed one would then go first
	var failing Failure

	for _, failure := range failures {
		if failure.count > 1 {
			failing = failure
		}
	}

	var subscriptions []*Subscription
	var last *Subscription
	byPosition := make(map[string]*Subscription)

	for _, eventType := range eventTypes() {
		from := replays[eventType].from.Format(timestampFormat)

		if eventType == failing.eventType {
			last = &Subscription{events: []string{eventType}, from: from, attempt: 1}
			continue
		}

		if byPosition[from] == nil {
			byPosition[from] = &Subscription{from: from, attempt: 1}
			subscriptions = append(subscriptions, byPosition[from])
		}

		byPosition[from].events = append(byPosition[from].events, eventType)
	}

	if last != nil {
		// the server sends the replay of the first request by itself, and merges those of the others in the order
		// of their timestamps, so each of the other requests goes first in turn, one after each failure
		if len(subscriptions) > 0 {
			first := (failing.count - 2) % len(subscriptions)
			subscriptions = append(subscriptions[first:], subscriptions[:first]...)
		}

		subscriptions = append(subscriptions, last)
	}

	for _, subscription := range subscriptions {
		c.send(subscription)
	}
}

func (c *Connection) send(subscription *Subscription) {
	request := JsonRpcRequest{
		JsonRPC: "2.0",
		Method:  "subscribe",
		Params: struct {
			Events []string `json:"events"`
			From   string   `json:"from"`
		}{
			Events: subscription.events,
			From:   subscription.from,
		},
		ID: uuid.NewString(),
	}

	// the server answers without waiting for a replay to end, so a long one does not use up this time
	subscription.timeout = time.AfterFunc(subscribeTimeout, func() {
		fmt.Printf("Subscription request %s timed out - reconnecting\n", request.ID)
		c.ws.Close()
	})
	c.pending[request.ID] = subscription

	// a failure to write also ends the read in listen()
	c.ws.WriteJSON(request)
}

// Reads what the client needs of the event now, because the integration code can change params
func newEvent(method string, params map[string]interface{}) Event {
	value, _ := params["timestamp"].(string)
	timestamp, _ := parseTimestamp(value)

	// A replayed event has the same hash, unless the user's access to its fields changed. It is then handled
	// again. Comparing only the timestamp and the record could drop one of two changes in the same millisecond.
	// The keys are sorted, so their order in the message does not matter.
	data, _ := json.Marshal([]interface{}{method, params})
	hash := sha256.Sum256(data)

	return Event{method, params, base64.RawURLEncoding.EncodeToString(hash[:]), timestamp}
}

// Returns how long to wait before the event is replayed, or 0 when it was handled
func handleEvent(event Event) time.Duration {
	for eventType, replay := range replays {
		// an earlier event arrived during the last one, so the stored position can be too late for it
		if replay.storedFrom(eventType).Before(replay.from) {
			replaysStored = false
		}
	}

	replay, position := moveBefore(event)

	if !handledBefore(event) {
		if err := callHandler(event); err != nil {
			delay := addFailure(event)
			fmt.Printf("Error handling event - reconnecting in %s to replay it: %v\n", delay, err)
			return delay
		}

		clearFailures(event)
	}

	if event.timestamp.IsZero() {
		return 0
	}

	// the first event shows that the replay started too late, so the position stays before it
	if len(replay.handled) == 0 {
		position = replay.from
	}

	// not past the present time, or one event with a wrong time would lose the later ones
	latest := earlier(event.timestamp, now()).Add(-replayOverlap)

	// never further back, because the events before the position can be forgotten
	if latest.After(position) {
		position = latest
	}

	if !position.Equal(replay.from) {
		replay.from = position
		replaysStored = false
	}

	if !replay.remembers(event.hash) {
		replay.remember(event)
		replaysStored = false
	}

	if !replaysStored {
		storeReplays()
	}

	return 0
}

// Without a valid timestamp, an equal event can be a new one, and the server does not replay it
func handledBefore(event Event) bool {
	replay := replays[event.method]

	return replay != nil && !event.timestamp.IsZero() && replay.remembers(event.hash)
}

// A panic in the integration code counts as an error, so that it does not end the client
func callHandler(event Event) (err error) {
	defer func() {
		if reason := recover(); reason != nil {
			err = fmt.Errorf("panic: %v\n%s", reason, debug.Stack())
		}
	}()

	return handler(event.method, event.params)
}

// The server replays only events later than the position, so this moves it to before the event until that is
// handled. Returns the position from before the move.
func moveBefore(event Event) (*Replay, time.Time) {
	replay, ok := replays[event.method]

	if !ok {
		// the server sends only the event types subscribed to, which all have a replay
		replay = &Replay{from: now()}
		replays[event.method] = replay
		replaysStored = false
	}

	position := replay.from

	if !event.timestamp.IsZero() && !event.timestamp.After(position) {
		replay.from = replay.startBefore(event)
		replaysStored = false
	}

	// before the event is handled, so that a client that stops during it replays it
	if !replaysStored {
		storeReplays()
	}

	return replay, position
}

// Returns the position from which the server replays an event that is not later than the present one
func (r *Replay) startBefore(event Event) time.Time {
	from := event.timestamp.Add(-time.Millisecond)

	if len(r.handled) > 0 {
		return from
	}

	// the replay started too late for the first event of a type, so others before it can still arrive
	// those from before FROM are not wanted
	start := event.timestamp.Add(-replayOverlap)

	if limit, ok := parseTimestamp(os.Getenv("FROM")); ok && limit.After(start) {
		start = limit
	}

	return earlier(from, start)
}

func (r *Replay) remembers(hash string) bool {
	for _, event := range r.handled {
		if event.hash == hash {
			return true
		}
	}

	return false
}

func (r *Replay) remember(event Event) {
	r.handled = append(r.handled, HandledEvent{event.hash, event.timestamp})
	excess := len(r.handled) - maxHandledEvents

	if excess <= 0 {
		return
	}

	var kept []HandledEvent

	// forgets the oldest first, but none that is still to come in a replay
	for _, handled := range r.handled {
		if excess > 0 && !handled.timestamp.After(r.from) {
			excess--
		} else {
			kept = append(kept, handled)
		}
	}

	r.handled = kept
}

// Returns how long to wait before the event is replayed
func addFailure(event Event) time.Duration {
	failure := Failure{event.hash, event.method, event.timestamp, 1}
	var others []Failure

	for _, other := range failures {
		if other.hash == event.hash {
			failure.count += other.count
		} else {
			others = append(others, other)
		}
	}

	failures = append(others, failure)

	return retryDelay(failure.count)
}

// Also clears those of earlier events of the type. They came before this one in the replay, so they no longer
// fail, but can have another hash than when they did.
func clearFailures(event Event) {
	var others []Failure

	for _, failure := range failures {
		if failure.eventType != event.method || failure.timestamp.After(event.timestamp) {
			others = append(others, failure)
		}
	}

	failures = others
}

func eventTypes() []string {
	var types []string
	seen := make(map[string]bool)

	for _, eventType := range strings.Split(os.Getenv("EVENTS"), ",") {
		eventType = strings.TrimSpace(eventType)

		if eventType != "" && !seen[eventType] {
			seen[eventType] = true
			types = append(types, eventType)
		}
	}

	return types
}

// The present time, as precise as a stored timestamp
func now() time.Time {
	return time.Now().UTC().Truncate(time.Millisecond)
}

func earlier(a time.Time, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}

	return b
}

// Accepts every form of a timestamp that the server does
func parseTimestamp(value string) (time.Time, bool) {
	value = strings.ToUpper(strings.Replace(strings.TrimSpace(value), " ", "T", 1))

	for _, zone := range []string{"Z07:00", "Z0700", "Z07"} {
		timestamp, err := time.Parse("2006-01-02T15:04:05"+zone, value)

		if err == nil {
			return timestamp.UTC().Truncate(time.Millisecond), true
		}
	}

	return time.Time{}, false
}

func loadReplays() {
	replays = make(map[string]*Replay)
	data, err := os.ReadFile(".replay_timestamp")

	if err != nil && !os.IsNotExist(err) {
		fmt.Println(err)
	}

	content := strings.TrimSpace(string(data))

	if shared, ok := parseTimestamp(content); ok {
		// earlier versions stored one timestamp for all event types
		for _, eventType := range eventTypes() {
			replays[eventType] = &Replay{from: earlier(shared, now())}
		}
	} else {
		loadStoredReplays(content)
	}

	if len(replays) == 0 && content != "" {
		fmt.Println("Invalid timestamp stored in \".replay_timestamp\"")
	}

	for eventType, replay := range replays {
		fmt.Println("Loaded replay timestamp from storage:", replay.from.Format(timestampFormat), eventType)
	}

	// earlier than now, because the clock of the client can be ahead of the server's
	start := now().Add(-replayOverlap)
	from := os.Getenv("FROM")
	missing := false

	// also a type added to EVENTS after the others were stored
	for _, eventType := range eventTypes() {
		if replays[eventType] != nil {
			continue
		}

		missing = true

		if from != "" {
			timestamp, ok := parseTimestamp(from)

			if !ok {
				fmt.Println("Environment variable FROM is not a valid timestamp:", from)
				os.Exit(1)
			}

			start = earlier(timestamp, now())
			fmt.Println("Loaded replay timestamp from environment:", from, eventType)
		}

		replays[eventType] = &Replay{from: start}
	}

	replaysStored = !missing
}

// Each line has a timestamp and an event type, with a hash between them when it is of a handled event
func loadStoredReplays(content string) {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)

		if len(fields) < 2 {
			continue
		}

		timestamp, ok := parseTimestamp(fields[0])

		if !ok {
			continue
		}

		if len(fields) == 2 {
			replays[fields[1]] = &Replay{from: timestamp}
		} else if replay := replays[fields[2]]; replay != nil {
			replay.handled = append(replay.handled, HandledEvent{fields[1], timestamp})
		}
	}

	// a position that comes from a handled event is right, even when it is past the present time: the clock of
	// the client is then behind, and events already handled would be handled again if it moved back
	for _, replay := range replays {
		if len(replay.handled) == 0 {
			replay.from = earlier(replay.from, now())
		}
	}
}

// Without this, a restart before the first event arrives skips the events sent in between.
// When FROM is set, a restart uses it again, and it would be ignored once a position is stored.
func storeFirstReplays() {
	if replaysStored || os.Getenv("FROM") != "" {
		return
	}

	// a file that cannot be read is left until an event arrives, as a restart before then may be able to read it
	if _, err := os.ReadFile(".replay_timestamp"); err == nil || os.IsNotExist(err) {
		storeReplays()
	}
}

// Writes everything each time, to stay simple. The positions go first, as a write that is cut short loses the end.
// The file is not emptied first, so that a failed write leaves the stored positions as they were.
func storeReplays() {
	if err := writeReplays(); err != nil {
		fmt.Println(err)
		replaysStored = false
		return
	}

	replaysStored = true
}

// The position to store is also before the events that wait, so that a client that stops replays them.
// The client itself keeps the later one, as it handles them before it subscribes again.
func (r *Replay) storedFrom(eventType string) time.Time {
	from := r.from

	for _, event := range waiting {
		if event.method == eventType && !event.timestamp.IsZero() && !event.timestamp.After(from) && !r.remembers(event.hash) {
			from = r.startBefore(event)
		}
	}

	return from
}

func writeReplays() error {
	var types []string

	for eventType := range replays {
		types = append(types, eventType)
	}

	sort.Strings(types)

	var positions, handled strings.Builder

	for _, eventType := range types {
		replay := replays[eventType]
		from := replay.storedFrom(eventType)
		fmt.Fprintf(&positions, "%s %s\n", from.Format(timestampFormat), eventType)

		// a replay includes these, so a restarted client has to skip them
		for _, event := range replay.handled {
			if event.timestamp.After(from) {
				fmt.Fprintf(&handled, "%s %s %s\n", event.timestamp.Format(timestampFormat), event.hash, eventType)
			}
		}
	}

	content := positions.String() + handled.String()
	f, err := os.OpenFile(".replay_timestamp", os.O_WRONLY|os.O_CREATE, 0666)

	if err != nil {
		return err
	}

	defer f.Close()

	info, err := f.Stat()

	if err != nil {
		return err
	}

	// spaces cover the rest of longer content, and are ignored when it is loaded if they cannot be cut off
	padding := ""

	if excess := info.Size() - int64(len(content)); excess > 0 {
		padding = strings.Repeat(" ", int(excess))
	}

	if _, err := f.WriteString(content + padding); err != nil {
		return err
	}

	if err := f.Sync(); err != nil {
		return err
	}

	return f.Truncate(int64(len(content)))
}
