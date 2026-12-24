package main

import (
	"crypto/sha256"
	// "crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

const (
	RECONNECT = iota
	EXIT      = iota
)

var action chan int

type JsonRpcRequest struct {
	JsonRPC string      `json:"jsonrpc"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params"`
	ID      string      `json:"id"`
}

type JsonRpcResponse struct {
	JsonRPC string `json:"jsonrpc"`
	Result  string `json:"result"`
	ID      string `json:"id"`
}

type PendingRequest struct {
	request JsonRpcRequest
	success func(result interface{}, id string)
	failure func(error interface{}, id string)
	timeout *time.Timer
}

// how long to wait for a heartbeat from the server before reconnecting
var heartbeatTimeout = 31 * time.Second
var heartbeatTimer *time.Timer
var pendingRequests map[string]PendingRequest

// how long to wait for the response to a subscription request, not counting the time that events take
var responseTimeout = 5 * time.Second

// subscribing again restores event types that the server stopped sending while access to them was lost
var resubscribeInterval = time.Hour
var subscribedAt time.Time

// where the replay of each event type starts on the next subscribe
// one position for all types would lose events of a type that the server stops sending for a time
var replayPositions map[string]time.Time

// how long before the latest event of a type its replay starts, because an event with an earlier
// timestamp can be published after it
const replayOverlap = 10 * time.Minute

// the least that a later event moves a position by, because the whole of .replay_timestamp is then written
const replayStep = time.Minute

type HandledEvent struct {
	eventType string
	timestamp time.Time
}

// the events handled that are later than the replay position of their type, by hash
// a replay includes them again, and the client then skips them
var handledEvents = make(map[string]HandledEvent)

// whether .replay_timestamp holds a line with the replay position of every event type, so that lines with
// handled events can be added to it
var replayStored bool

// whether .replay_timestamp exists but could not be read when the client started
var replayUnread bool

const timestampFormat = "2006-01-02T15:04:05.000Z"

func notification(method string, params map[string]interface{}) {
	fmt.Println("method:", method)
	fmt.Println("params:")
	b, _ := json.MarshalIndent(params, "", "  ")
	fmt.Println(string(b))

	/* ENTER YOUR INTEGRATION CODE HERE */
	/* method contains the event type e.g. vulnerability-created */
	/* params contains the event body e.g. JSON object with timestamp & vulnerability details */
	/* set a timeout on network calls: no more events arrive, and the client cannot reconnect, until this returns */
	/* handle errors here: an event that crashes the client is sent again each time the client starts */
}

func connect() {
	if heartbeatTimer != nil {
		heartbeatTimer.Stop()
	}

	pendingRequests = make(map[string]PendingRequest)

	hostname, found := os.LookupEnv("HOSTNAME")

	if !found {
		fmt.Println("Environment variable HOSTNAME is undefined")
		action <- EXIT
		return
	}

	_, found = os.LookupEnv("EVENTS")

	if !found {
		fmt.Println("Environment variable EVENTS is undefined")
		action <- EXIT
		return
	}

	if len(eventTypes()) == 0 {
		fmt.Println("Environment variable EVENTS has no event types")
		action <- EXIT
		return
	}

	apiKey, found := os.LookupEnv("X_SSAPI_KEY")

	if !found {
		fmt.Println("Environment variable X_SSAPI_KEY is undefined")
		action <- EXIT
		return
	}

	port, found := os.LookupEnv("PORT")

	if !found {
		port = "443"
	}

	// the stored copy is read only when the client starts
	if replayPositions == nil && !loadReplay() {
		action <- EXIT
		return
	}

	url := fmt.Sprintf("wss://%s:%s/api/ss/events", hostname, port)

	headers := make(http.Header)
	headers.Add("X-SSAPI-KEY", apiKey)

	dialer := websocket.DefaultDialer

	// uncomment the following, and the crypto/tls import, to trust all certificates
	// this is not secure: anyone who can intercept the connection can read the API key
	// dialer.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}

	c, _, err := dialer.Dial(url, headers)

	if err != nil {
		fmt.Println(err)

		if c != nil {
			c.Close()
		}

		action <- RECONNECT
		return
	}

	heartbeat(c)
	subscribe(c, true)

	go listen(c)
}

func listen(c *websocket.Conn) {
	for {
		_, data, err := c.ReadMessage()

		if err != nil {
			fmt.Println(err)
			break
		}

		var payload map[string]interface{}

		err = json.Unmarshal(data, &payload)

		if err != nil {
			fmt.Println(err)
			continue
		}

		if payload["jsonrpc"] == "2.0" {
			method, method_ok := payload["method"]
			id, id_ok := payload["id"]
			result, result_ok := payload["result"]
			error, error_ok := payload["error"]

			if method_ok && !id_ok {
				waiting := stopResponseTimeouts()
				handleEvent(method.(string), payload["params"].(map[string]interface{}), len(waiting) > 0)

				for _, timer := range waiting {
					timer.Reset(responseTimeout)
				}
			} else if method_ok && id_ok {
				if method == "heartbeat" {
					c.WriteJSON(JsonRpcResponse{
						JsonRPC: "2.0",
						Result:  time.Now().Format(time.RFC3339),
						ID:      id.(string),
					})

					heartbeat(c)

					// done here, and not by a timer, because only this goroutine can write to the connection
					if time.Since(subscribedAt) >= resubscribeInterval {
						subscribe(c, false)
					}
				}
			} else if result_ok && id_ok {
				pendingRequest, ok := pendingRequests[id.(string)]

				if ok {
					pendingRequest.timeout.Stop()
					pendingRequest.success(result, id.(string))
				}

			} else if error_ok && id_ok {
				pendingRequest, ok := pendingRequests[id.(string)]

				if ok {
					pendingRequest.timeout.Stop()
					pendingRequest.failure(error, id.(string))
				}
			}
		}
	}

	c.Close()

	// no response can arrive on this connection any more, and the client subscribes again on the next one
	for _, pendingRequest := range pendingRequests {
		pendingRequest.timeout.Stop()
	}

	action <- RECONNECT
}

// The response to a request can be waiting behind the events replayed for an earlier one, so handling an event
// must not use up the time allowed for it. Returns the timers of the responses that the client still waits for.
func stopResponseTimeouts() []*time.Timer {
	var waiting []*time.Timer

	for _, pendingRequest := range pendingRequests {
		// false when it already timed out
		if pendingRequest.timeout.Stop() {
			waiting = append(waiting, pendingRequest.timeout)
		}
	}

	return waiting
}

func handleEvent(method string, params map[string]interface{}, subscribing bool) {
	value, _ := params["timestamp"].(string)
	timestamp, ok := parseTimestamp(value)

	if !ok {
		// it cannot be replayed, and an equal event can be a new one
		notification(method, params)
		return
	}

	// done before notification(), because the integration code can change params
	hash := hashEvent(method, params)

	if _, handled := handledEvents[hash]; handled {
		return
	}

	// only events later than the position are replayed, so move it to before this one
	// it stays there until a later event moves it on, because other events can be as late as this one
	// a replay before then repeats events that were already forgotten, which is better than losing any
	// that happens once: a replay is in the order of the timestamps, so its later events move the position on again
	if !timestamp.After(replayPositions[method]) {
		replayPositions[method] = timestamp.Add(-time.Millisecond)
		storeReplay()
	}

	notification(method, params)

	// store this last, so that the event is replayed if the client stops while handling it
	handledEvents[hash] = HandledEvent{method, timestamp}
	position := timestamp.Add(-replayOverlap)

	// the server can send an event just before it reads a request to subscribe again, and then the replay
	// the events handled before are remembered until the response, because that replay includes them
	// after the response, it sends the replay before any newer event
	if subscribing || position.Sub(replayPositions[method]) < replayStep {
		storeHandledEvent(hash)
		return
	}

	replayPositions[method] = position

	for handledHash, event := range handledEvents {
		if event.eventType == method && !event.timestamp.After(position) {
			delete(handledEvents, handledHash)
		}
	}

	storeReplay()
}

// A replayed event has the same hash, unless the user's access to its fields changed. It is then handled
// again. Comparing only the timestamp and the record could drop one of two changes in the same millisecond.
func hashEvent(method string, params map[string]interface{}) string {
	// the keys are sorted, so their order in the message does not matter
	data, _ := json.Marshal([]interface{}{method, params})
	hash := sha256.Sum256(data)

	return base64.RawURLEncoding.EncodeToString(hash[:16])
}

func heartbeat(c *websocket.Conn) {
	if heartbeatTimer != nil {
		heartbeatTimer.Stop()
	}

	heartbeatTimer = time.AfterFunc(heartbeatTimeout, func() {
		fmt.Println("No heartbeat received - closing the connection")

		// this ends the read in listen(), which then reconnects
		c.Close()
	})
}

func eventTypes() []string {
	var types []string

	for _, eventType := range strings.Split(os.Getenv("EVENTS"), ",") {
		eventType = strings.TrimSpace(eventType)

		if eventType != "" {
			types = append(types, eventType)
		}
	}

	return types
}

// Accepts every form of a timestamp that the server does
func parseTimestamp(value string) (time.Time, bool) {
	value = strings.ToUpper(strings.Replace(strings.TrimSpace(value), " ", "T", 1))

	for _, zone := range []string{"Z07:00", "Z0700", "Z07"} {
		timestamp, err := time.Parse("2006-01-02T15:04:05"+zone, value)

		if err == nil {
			return timestamp.UTC(), true
		}
	}

	return time.Time{}, false
}

// Returns false when the client cannot start, because FROM is needed but is not valid
func loadReplay() bool {
	positions := make(map[string]time.Time)
	data, err := os.ReadFile(".replay_timestamp")

	if err != nil && !os.IsNotExist(err) {
		fmt.Println(err)
		replayUnread = true
	}

	content := strings.TrimSpace(string(data))
	shared, shared_ok := parseTimestamp(content)

	if shared_ok {
		// earlier versions stored one timestamp for all event types
		for _, eventType := range eventTypes() {
			positions[eventType] = shared
		}
	} else {
		for _, line := range strings.Split(content, "\n") {
			fields := strings.Fields(line)

			if len(fields) < 2 {
				continue
			}

			timestamp, ok := parseTimestamp(fields[0])

			if ok && len(fields) == 2 {
				positions[fields[1]] = timestamp
			} else if ok && len(fields) == 3 {
				handledEvents[fields[1]] = HandledEvent{fields[2], timestamp}
			}
		}
	}

	if len(positions) == 0 && content != "" {
		fmt.Println("Invalid timestamp stored in \".replay_timestamp\"")
	}

	for eventType, position := range positions {
		fmt.Println("Loaded replay timestamp from storage:", position.Format(timestampFormat), eventType)
	}

	start := time.Now().UTC()
	replayStored = !shared_ok && strings.HasSuffix(string(data), "\n")

	for _, eventType := range eventTypes() {
		if _, ok := positions[eventType]; ok {
			continue
		}

		if from := os.Getenv("FROM"); from != "" {
			var ok bool
			start, ok = parseTimestamp(from)

			if !ok {
				fmt.Println("Environment variable FROM is not a valid timestamp:", from)
				return false
			}

			fmt.Println("Loaded replay timestamp from environment:", from, eventType)
		}

		positions[eventType] = start
		replayStored = false
	}

	replayPositions = positions

	return true
}

// Without this, a restart before the first event is handled skips the events sent in between.
// When FROM is set, a restart uses it again, so there is nothing to store.
// A file that could not be read is left until an event is handled, as a restart before then can read it.
func storeFirstReplay() {
	if !replayStored && !replayUnread && os.Getenv("FROM") == "" {
		storeReplay()
	}
}

func handledEventLine(hash string, event HandledEvent) string {
	return event.timestamp.Format(timestampFormat) + " " + hash + " " + event.eventType + "\n"
}

// Adds a line to the file, because writing all of it for every event is slow when there are many
func storeHandledEvent(hash string) {
	if !replayStored {
		storeReplay()
		return
	}

	f, err := os.OpenFile(".replay_timestamp", os.O_WRONLY|os.O_APPEND, 0)

	if err == nil {
		_, err = f.WriteString(handledEventLine(hash, handledEvents[hash]))
		f.Close()
	}

	if err != nil {
		// the file was removed, or has part of the line
		storeReplay()
	}
}

// The file has a line with the replay position and name of each event type, and then one with the timestamp,
// hash and event type of each handled event. The positions go first, as a write that is cut short loses the end.
// The new content is written over the last one, without emptying the file first,
// so that the last one is kept if the client stops or the write fails
func storeReplay() {
	replayStored = false

	var lines []string

	for eventType, position := range replayPositions {
		lines = append(lines, position.Format(timestampFormat)+" "+eventType+"\n")
	}

	sort.Strings(lines)

	for hash, event := range handledEvents {
		lines = append(lines, handledEventLine(hash, event))
	}

	content := strings.Join(lines, "")

	f, err := os.OpenFile(".replay_timestamp", os.O_WRONLY|os.O_CREATE, 0666)

	if err != nil {
		fmt.Println(err)
		return
	}

	defer f.Close()

	_, err = f.WriteString(content)

	if err != nil {
		fmt.Println(err)
		return
	}

	// remove what is left of longer content
	err = f.Truncate(int64(len(content)))

	if err != nil {
		fmt.Println(err)
		return
	}

	replayStored = true
}

// Sends one request for each replay position, with every event type that has it.
// The server answers a request for event types that the user cannot access with an empty list, not an error.
// It handles the requests at the same time and responds to each before its replay, so they can share one timeout.
// A failure to subscribe again leaves the subscriptions as they were, so the client goes on without exiting.
func subscribe(c *websocket.Conn, exitOnFailure bool) {
	subscribedAt = time.Now()

	var positions []string
	typesByPosition := make(map[string][]string)

	for _, eventType := range eventTypes() {
		position := replayPositions[eventType].Format(timestampFormat)

		if typesByPosition[position] == nil {
			positions = append(positions, position)
		}

		typesByPosition[position] = append(typesByPosition[position], eventType)
	}

	for _, position := range positions {
		sendSubscription(c, typesByPosition[position], position, exitOnFailure)
	}
}

func sendSubscription(c *websocket.Conn, events []string, from string, exitOnFailure bool) {
	outcome := "trying again later"

	if exitOnFailure {
		outcome = "exiting"
	}

	request := JsonRpcRequest{
		JsonRPC: "2.0",
		Method:  "subscribe",
		Params: struct {
			Events []string `json:"events"`
			From   string   `json:"from"`
		}{
			Events: events,
			From:   from,
		},
		ID: uuid.NewString(),
	}

	pendingRequests[request.ID] = PendingRequest{
		request: request,
		success: func(result interface{}, id string) {
			delete(pendingRequests, request.ID)
			storeFirstReplay()
			fmt.Println("Subscribed to the following events:", result)
		},
		failure: func(error interface{}, id string) {
			delete(pendingRequests, request.ID)
			fmt.Printf("Subscription request %s failed - %s\n", request.ID, outcome)

			if exitOnFailure {
				action <- EXIT
			}
		},
		timeout: time.AfterFunc(responseTimeout, func() {
			// this runs on its own goroutine, so it must not change pendingRequests
			fmt.Printf("Subscription request %s timed out - %s\n", request.ID, outcome)

			if exitOnFailure {
				action <- EXIT
			}
		}),
	}

	c.WriteJSON(request)
}

func main() {
	pendingRequests = make(map[string]PendingRequest)

	action = make(chan int, 1)
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)

	connect()

	for {
		select {
		case code := <-action:
			if code == RECONNECT {
				if heartbeatTimer != nil {
					heartbeatTimer.Stop()
				}

				time.AfterFunc(time.Second, func() {
					connect()
				})
			} else if code == EXIT {
				os.Exit(0)
			}

		case <-interrupt:
			os.Exit(0)
		}
	}
}
