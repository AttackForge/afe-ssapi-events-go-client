package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Runs the client as a child process against a local mock of the Events API.
// The made-up events reach notification(), so any integration code there runs on them.

const (
	runClient            = "SSAPI_EVENTS_TEST_RUN_CLIENT"
	setConnectTimeout    = "SSAPI_EVENTS_TEST_CONNECT_TIMEOUT"
	setHeartbeatTimeout  = "SSAPI_EVENTS_TEST_HEARTBEAT_TIMEOUT"
	setReplyInterval     = "SSAPI_EVENTS_TEST_REPLY_INTERVAL"
	setSubscribeTimeout  = "SSAPI_EVENTS_TEST_SUBSCRIBE_TIMEOUT"
	setReconnectInterval = "SSAPI_EVENTS_TEST_RECONNECT_INTERVAL"
	setUnauthorizedDelay = "SSAPI_EVENTS_TEST_UNAUTHORIZED_DELAY"
	apiKey               = "test-key"
	from                 = "2026-01-01T00:00:00.000Z"
	created              = "vulnerability-created"
	updated              = "vulnerability-updated"
	project              = "project-created"
	timeout              = 15 * time.Second
)

// The child process is this test binary, started again with runClient set
func TestMain(m *testing.M) {
	if os.Getenv(runClient) != "" {
		setDuration(&connectTimeout, setConnectTimeout)
		setDuration(&heartbeatTimeout, setHeartbeatTimeout)
		setDuration(&replyInterval, setReplyInterval)
		setDuration(&subscribeTimeout, setSubscribeTimeout)
		setDuration(&reconnectInterval, setReconnectInterval)
		setDuration(&unauthorizedDelay, setUnauthorizedDelay)
		handler = handle

		main()
		return
	}

	os.Exit(m.Run())
}

func setDuration(duration *time.Duration, name string) {
	if value := os.Getenv(name); value != "" {
		parsed, err := time.ParseDuration(value)

		if err != nil {
			panic(err)
		}

		*duration = parsed
	}
}

// Runs in the client. Files in its directory, named after the ID of an event, make that event fail or block.
func handle(method string, params map[string]interface{}) error {
	err := notification(method, params)
	id := fmt.Sprint(params["id"])
	exists := func(action string) bool {
		_, err := os.Stat(action + "-" + id)
		return err == nil
	}

	fmt.Println("started " + id)

	for exists("block") {
		time.Sleep(10 * time.Millisecond)
	}

	if exists("panic") {
		panic("panic of " + id)
	}

	if exists("fail") {
		return errors.New("failure of " + id)
	}

	// Integration code can change params, which must not affect the replay
	if params != nil {
		params["timestamp"] = "changed"
	}

	fmt.Println("handled " + id)

	return err
}

func TestExitsWhenARequiredVariableIsMissing(t *testing.T) {
	for _, name := range []string{"HOSTNAME", "EVENTS", "X_SSAPI_KEY"} {
		name := name

		t.Run(name, func(t *testing.T) {
			c := newClient(t)
			delete(c.env, name)
			c.start()

			c.waitForExit(1)
			c.waitForOutput("Environment variable " + name + " is undefined")
		})
	}
}

func TestExitsWhenASettingIsNotValid(t *testing.T) {
	for name, test := range map[string]struct{ value, output string }{
		"EVENTS": {" , ", "Environment variable EVENTS has no event types"},
		"FROM":   {"yesterday", "Environment variable FROM is not a valid timestamp: yesterday"},
	} {
		name, test := name, test

		t.Run(name, func(t *testing.T) {
			c := newClient(t)
			c.env[name] = test.value
			c.start()

			c.waitForExit(1)
			c.waitForOutput(test.output)
		})
	}
}

func TestSendsTheAPIKeyAndSubscribesToTheEvents(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, requests := c.subscribed()

	if path := conn.request.URL.Path; path != "/api/ss/events" {
		t.Errorf("path = %q", path)
	}

	if key := conn.request.Header.Get("X-SSAPI-KEY"); key != apiKey {
		t.Errorf("X-SSAPI-KEY = %q, want %q", key, apiKey)
	}

	c.checkPositions(requests, created+","+updated+" "+from)
	c.waitForOutput("Subscribed to the following events:")
}

func TestDoesNotConnectWhenTheCertificateIsNotTrusted(t *testing.T) {
	c := newClient(t)
	delete(c.env, "SSL_CERT_FILE")
	c.start()

	c.waitForOutput("x509: ")

	select {
	case <-c.connections:
		c.fail("The client connected")
	default:
	}
}

func TestAnswersAHeartbeat(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.subscribed()
	c.sendHeartbeat(conn)
}

func TestAnswersAHeartbeatWhileAnEventIsHandled(t *testing.T) {
	c := newClient(t)
	c.control("block", "a")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:04:05.678Z")
	c.waitForOutput("started a\n")
	c.sendHeartbeat(conn)
	c.checkHandled("a", 0)
}

func TestStopsReadingWhileTooManyEventsWait(t *testing.T) {
	c := newClient(t)
	c.control("block", "a")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.waitForOutput("started a\n")
	last := c.sendEvents(conn, maxQueuedEvents)
	c.send(conn, message{"method": "heartbeat", "id": "heartbeat"})
	replies := make(chan error, 1)

	go func() {
		var reply message
		replies <- conn.ReadJSON(&reply)
	}()

	select {
	case <-replies:
		c.fail("The client read more messages")
	case <-time.After(500 * time.Millisecond):
	}

	c.release("block", "a")

	if err := <-replies; err != nil {
		c.fail("The client did not read on: " + err.Error())
	}

	c.waitForHandled(last)
}

func TestDoesNotTimeOutARequestWhileTooManyEventsWait(t *testing.T) {
	c := newClient(t)
	c.env[setSubscribeTimeout] = "2s"
	c.store("2026-01-02T03:00:00.000Z " + created + "\n2026-01-03T03:00:00.000Z " + updated + "\n")
	c.control("block", "a")
	c.start()
	conn := c.accept()
	first, second := c.subscription(conn), c.subscription(conn)
	c.confirm(conn, first)
	c.refuse(conn, second, -32000)
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.waitForOutput("started a\n")
	c.sendEvents(conn, maxQueuedEvents)
	c.confirm(conn, c.subscription(conn))
	time.Sleep(2500 * time.Millisecond)
	c.release("block", "a")
	c.sendHeartbeat(conn)

	if strings.Contains(c.output.String(), " timed out - reconnecting") {
		c.fail("The request timed out")
	}
}

// The client cannot stop reading then, because the answer comes after the events
func TestReconnectsWhenTooManyEventsWaitForAnAnswer(t *testing.T) {
	c := newClient(t)
	c.start()
	conn := c.accept()
	c.subscription(conn)
	last := c.sendEvents(conn, maxQueuedEvents)

	c.subscribed()
	c.checkHandled(last, 1)
}

func TestDoesNotCountAConnectionWithTooManyEventsAsFailed(t *testing.T) {
	c := newClient(t)
	c.start()
	c.attempt()
	conn := c.accept()
	c.subscription(conn)
	c.refusals <- http.StatusServiceUnavailable
	c.sendEvents(conn, maxQueuedEvents)
	c.checkWait(c.attempt(), c.attempt(), time.Second)
}

// Otherwise every connection could end in the same way, as skipping these events does not move the position
func TestDoesNotReconnectWhenManyHandledEventsArriveBeforeTheAnswer(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.subscribed()
	c.waitForHandled(c.sendEvents(conn, maxQueuedEvents))
	conn.Close()

	conn = c.accept()
	first, second := c.subscription(conn), c.subscription(conn)
	c.confirm(conn, first)
	c.sendEvents(conn, maxQueuedEvents)
	c.confirm(conn, second)
	c.sendHeartbeat(conn)
	c.sendEvent(conn, created, "end", "2026-01-02T04:01:00.000Z")
	c.waitForHandled("end")
	c.checkHandled("event0", 1)
}

func TestDeliversAnEventToNotification(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.subscribed()

	params := message{
		"timestamp":     "2026-01-02T03:04:05.678Z",
		"vulnerability": message{"id": "example"},
	}
	c.send(conn, message{"method": created, "params": params})

	want, err := json.MarshalIndent(params, "", "  ")

	if err != nil {
		t.Fatal(err)
	}

	c.waitForOutput("method: " + created + "\n")
	c.waitForOutput(string(want))
}

// Scenario 1
func TestReplaysEachEventTypeFromItsOwnPosition(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:04:05.678Z")
	c.waitForHandled("a")
	conn.Close()

	_, requests := c.subscribed()
	c.checkPositions(requests, created+" 2026-01-02T02:54:05.678Z", updated+" "+from)
}

// Scenario 2
func TestHandlesAnEventPublishedLateAndSkipsThoseHandledBefore(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.waitForHandled("a")
	conn.Close()

	conn, _ = c.subscribed()
	c.sendEvent(conn, created, "late", "2026-01-02T03:05:00.000Z")
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.sendEvent(conn, created, "end", "2026-01-02T03:10:00.001Z")
	c.waitForHandled("end")
	c.checkHandled("late", 1)
	c.checkHandled("a", 1)
	c.waitForStored("2026-01-02T03:00:00.001Z " + created)
	c.stop()
	c.start()

	conn, requests := c.subscribed()
	c.checkPositions(requests, created+" 2026-01-02T03:00:00.001Z", updated+" "+from)
	c.sendEvent(conn, created, "late", "2026-01-02T03:05:00.000Z")
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.sendEvent(conn, created, "end", "2026-01-02T03:10:00.001Z")
	c.sendEvent(conn, created, "end2", "2026-01-02T03:10:00.002Z")
	c.waitForHandled("end2")
	c.checkHandled("late", 1)
	c.checkHandled("a", 1)
	c.checkHandled("end", 1)
}

// Scenario 3
func TestKeepsThePositionWhenAnEarlierEventIsHandled(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:30:00.000Z")
	c.sendEvent(conn, created, "early", "2026-01-02T03:00:00.000Z")
	c.waitForHandled("early")
	conn.Close()

	_, requests := c.subscribed()
	c.checkPositions(requests, created+" 2026-01-02T03:20:00.000Z", updated+" "+from)
}

// While it is not handled, the position is before the event, so that a client that stops replays it
func TestReplaysAnEarlierEventThatWasNotHandled(t *testing.T) {
	c := newClient(t)
	c.control("block", "early")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:30:00.000Z")
	c.sendEvent(conn, created, "early", "2026-01-02T03:00:00.000Z")
	c.waitForOutput("started early\n")
	c.stop()
	c.start()

	_, requests := c.subscribed()
	c.checkPositions(requests, created+" 2026-01-02T02:59:59.999Z", updated+" "+from)
}

func TestReplaysAnEarlierEventThatWaitedWhenTheClientStopped(t *testing.T) {
	c := newClient(t)
	c.control("block", "b")
	c.control("block", "c")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:30:00.000Z")
	c.sendEvent(conn, updated, "b", "2026-01-02T03:30:00.000Z")
	c.sendEvent(conn, created, "early", "2026-01-02T03:00:00.000Z")
	c.sendEvent(conn, updated, "c", "2026-01-02T03:30:00.001Z")
	c.sendEvent(conn, created, "waiting", "2026-01-02T03:05:00.000Z")
	c.sendHeartbeat(conn)
	c.release("block", "b")
	c.waitForOutput("started c\n")
	c.checkHandled("early", 1)
	c.stop()
	c.start()

	_, requests := c.subscribed()
	c.checkPositions(requests, created+" 2026-01-02T03:04:59.999Z", updated+" 2026-01-02T03:20:00.000Z")
}

func TestStoresThePositionBeforeAnEarlierEventThatArrivedDuringAnother(t *testing.T) {
	c := newClient(t)
	c.control("block", "b")
	c.control("block", "c")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:30:00.000Z")
	c.sendEvent(conn, updated, "b", "2026-01-02T03:30:00.000Z")
	c.waitForOutput("started b\n")
	c.sendEvent(conn, updated, "c", "2026-01-02T03:30:00.001Z")
	c.sendEvent(conn, created, "waiting", "2026-01-02T03:05:00.000Z")
	c.sendHeartbeat(conn)
	c.release("block", "b")
	c.waitForOutput("started c\n")
	c.stop()
	c.start()

	_, requests := c.subscribed()
	c.checkPositions(requests, created+" 2026-01-02T03:04:59.999Z", updated+" 2026-01-02T03:20:00.000Z")
}

// Scenario 4
func TestMovesTheStartToBeforeAnEarlierFirstEvent(t *testing.T) {
	c := newClient(t)
	delete(c.env, "FROM")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.waitForHandled("a")
	conn.Close()

	_, requests := c.subscribed()

	if first := requests[0]; first.events != created || first.from != "2026-01-02T03:00:00.000Z" {
		t.Errorf("first request = %v", first)
	}
}

func TestStoresTheStartBeforeAnEarlierFirstEventThatWaits(t *testing.T) {
	c := newClient(t)
	delete(c.env, "FROM")
	c.control("block", "a")
	c.control("block", "b")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.sendEvent(conn, created, "b", "2026-01-02T03:10:00.001Z")
	c.sendEvent(conn, updated, "waiting", "2026-01-02T03:20:00.000Z")
	c.waitForOutput("started a\n")
	c.sendHeartbeat(conn)
	c.release("block", "a")
	c.waitForOutput("started b\n")
	c.stop()
	c.start()

	_, requests := c.subscribed()
	c.checkPositions(requests, created+" 2026-01-02T03:00:00.000Z", updated+" 2026-01-02T03:10:00.000Z")
}

// Scenario 5
func TestDoesNotMoveTheStartToBeforeFROM(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2025-12-31T23:59:59.900Z")
	c.waitForHandled("a")
	conn.Close()

	_, requests := c.subscribed()
	c.checkPositions(requests, created+" 2025-12-31T23:59:59.899Z", updated+" "+from)
}

// Scenario 6
func TestDoesNotMoveThePositionPastThePresentTime(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "future", time.Now().Add(24*time.Hour).UTC().Format(timestampFormat))
	c.sendEvent(conn, created, "a", time.Now().UTC().Format(timestampFormat))
	c.waitForHandled("a")
	conn.Close()

	_, requests := c.subscribed()
	position, ok := parseTimestamp(requests[0].from)

	if age := time.Since(position); !ok || requests[0].events != created || age < 10*time.Minute || age > 11*time.Minute {
		t.Errorf("first request = %v, want a position ten minutes ago", requests[0])
	}
}

// Scenario 7
func TestSkipsEveryHandledEventInAReplayOfMoreThanItRemembers(t *testing.T) {
	c := newClient(t)
	c.start()
	start := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	count := maxHandledEvents + 100
	send := func(conn connection) {
		for i := 0; i < count; i++ {
			timestamp := start.Add(time.Duration(i) * time.Millisecond).Format(timestampFormat)
			c.sendEvent(conn, created, fmt.Sprint("event", i), timestamp)
		}
	}

	conn, _ := c.subscribed()
	send(conn)
	c.waitForHandled(fmt.Sprint("event", count-1))
	conn.Close()

	conn, _ = c.subscribed()
	send(conn)
	c.sendEvent(conn, created, "end", "2026-01-02T03:01:00.000Z")
	c.waitForHandled("end")

	if handled := strings.Count(c.output.String(), "handled event"); handled != count {
		t.Errorf("handled %d events, want %d", handled, count)
	}
}

func TestForgetsTheOldestEventsBeforeThePosition(t *testing.T) {
	replay := &Replay{from: time.Unix(100, 0)}

	for i := 0; i < maxHandledEvents; i++ {
		replay.remember(Event{hash: fmt.Sprint(i), timestamp: time.Unix(100+int64(i%2), 0)})
	}

	replay.remember(Event{hash: "new", timestamp: time.Unix(101, 0)})

	if len(replay.handled) != maxHandledEvents || replay.remembers("0") || !replay.remembers("1") || !replay.remembers("new") {
		t.Errorf("remembers %d events", len(replay.handled))
	}
}

// Scenario 8
func TestHandlesNoEventBeforeEveryRequestIsAnswered(t *testing.T) {
	c := newClient(t)
	c.store("2026-01-02T03:00:00.000Z " + created + "\n2026-01-03T03:00:00.000Z " + updated + "\n")
	c.control("block", "a")
	c.start()
	conn := c.accept()
	first, second := c.subscription(conn), c.subscription(conn)
	c.confirm(conn, first)
	c.sendEvent(conn, created, "a", "2026-01-02T04:00:00.000Z")
	c.sendHeartbeat(conn)
	time.Sleep(500 * time.Millisecond)

	if strings.Contains(c.output.String(), "started a\n") {
		c.fail("The event was handled before the second answer")
	}

	c.confirm(conn, second)
	c.waitForOutput("started a\n")
}

func TestHandlesTheEventsReceivedWhenTheConnectionEndsBeforeEveryAnswer(t *testing.T) {
	c := newClient(t)
	c.start()
	conn := c.accept()
	c.subscription(conn)
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	conn.Close()

	_, requests := c.subscribed()
	c.checkHandled("a", 1)
	c.checkPositions(requests, created+" 2026-01-02T03:00:00.000Z", updated+" "+from)
}

// Scenario 9
func TestSubscribesAgainOnTheSameConnectionWhenRefused(t *testing.T) {
	c := newClient(t)
	c.start()
	conn := c.accept()

	request := c.subscription(conn)
	refused := time.Now()
	c.refuse(conn, request, -32001)

	request = c.subscription(conn)
	c.checkWait(refused, time.Now(), time.Second)
	refused = time.Now()
	c.refuse(conn, request, -32603)

	request = c.subscription(conn)
	c.checkWait(refused, time.Now(), 2*time.Second)
	c.checkPositions([]subscription{request}, created+","+updated+" "+from)
	c.confirm(conn, request)

	c.sendEvent(conn, created, "a", "2026-01-02T03:04:05.678Z")
	c.waitForHandled("a")
}

// Scenario 10
func TestHandlesTheEventsOfOneRequestWhileAnotherIsRefused(t *testing.T) {
	c := newClient(t)
	c.store("2026-01-02T03:00:00.000Z " + created + "\n2026-01-03T03:00:00.000Z " + updated + "\n")
	c.start()
	conn := c.accept()
	first, second := c.subscription(conn), c.subscription(conn)
	c.confirm(conn, first)
	c.refuse(conn, second, -32000)
	c.sendEvent(conn, created, "a", "2026-01-02T04:00:00.000Z")
	c.waitForHandled("a")

	second = c.subscription(conn)
	c.checkPositions([]subscription{second}, updated+" 2026-01-03T03:00:00.000Z")
	c.refuse(conn, second, -32000)
	c.sendEvent(conn, created, "b", "2026-01-02T04:00:00.001Z")
	c.waitForHandled("b")
}

// Scenario 11
func TestReconnectsWhenARequestIsNotAnswered(t *testing.T) {
	c := newClient(t)
	c.env[setSubscribeTimeout] = "500ms"
	c.start()
	first := c.attempt()
	second := c.attempt()
	third := c.attempt()
	c.waitForOutput(" timed out - reconnecting")
	c.checkWait(first.Add(500*time.Millisecond), second, time.Second)
	c.checkWait(second.Add(500*time.Millisecond), third, 2*time.Second)
}

// Scenario 12
func TestExitsWhenTheRequestIsWrong(t *testing.T) {
	c := newClient(t)
	c.start()
	conn := c.accept()
	c.refuse(conn, c.subscription(conn), -32602)
	c.waitForExit(1)
	c.waitForOutput("The request is wrong - exiting")
}

func TestExitsAfterTheEventsWhenARequestSentAgainIsWrong(t *testing.T) {
	c := newClient(t)
	c.store("2026-01-02T03:00:00.000Z " + created + "\n2026-01-03T03:00:00.000Z " + updated + "\n")
	c.control("block", "a")
	c.start()
	conn := c.accept()
	first, second := c.subscription(conn), c.subscription(conn)
	c.confirm(conn, first)
	c.refuse(conn, second, -32000)
	c.sendEvent(conn, created, "a", "2026-01-02T04:00:00.000Z")
	c.send(conn, message{"method": created, "params": message{"id": "b"}})
	c.waitForOutput("started a\n")
	c.refuse(conn, c.subscription(conn), -32602)
	c.waitForOutput("The request is wrong - exiting")
	c.release("block", "a")

	c.waitForExit(1)
	c.checkHandled("a", 1)
	c.checkHandled("b", 1)
}

// Scenario 13
func TestConnectsAgainWhenTheHandshakeIsNotCompleted(t *testing.T) {
	c := newClient(t)
	c.env[setConnectTimeout] = "500ms"
	c.refusals <- 0
	c.start()
	c.subscribed()
}

// Scenario 13a
func TestExitsWhenTheConnectionIsForbidden(t *testing.T) {
	c := newClient(t)
	c.refusals <- http.StatusForbidden
	c.start()
	c.waitForExit(1)
	c.waitForOutput("The server refused the connection with status 403")
}

// Scenario 13b
func TestExitsAfterTheEventWhenTheConnectionIsClosedWith1008(t *testing.T) {
	c := newClient(t)
	c.control("block", "a")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:04:05.678Z")
	c.sendEvent(conn, created, "b", "2026-01-02T03:04:05.679Z")
	c.waitForOutput("started a\n")
	reason := websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "The key is not valid")
	conn.WriteControl(websocket.CloseMessage, reason, time.Now().Add(timeout))
	c.checkNoConnection(1500*time.Millisecond, "The client connected again")
	c.release("block", "a")

	c.waitForExit(1)
	c.waitForOutput("The key is not valid")
	c.checkHandled("a", 1)
	c.checkHandled("b", 1)
}

// Scenario 13c
func TestWaitsLongerWhenTheConnectionIsUnauthorized(t *testing.T) {
	c := newClient(t)
	c.env[setUnauthorizedDelay] = "3s"
	c.refusals <- http.StatusUnauthorized
	c.start()
	first := c.attempt()
	c.waitForOutput("Check X_SSAPI_KEY - trying again in 3s")
	c.checkWait(first, c.attempt(), 3*time.Second)
}

// Scenario 13d
func TestWaitsLongerAfterEachFailedConnectionUntilOneWorks(t *testing.T) {
	c := newClient(t)
	c.refusals <- http.StatusServiceUnavailable
	c.refusals <- http.StatusServiceUnavailable
	c.start()
	first := c.attempt()
	second := c.attempt()
	third := c.attempt()
	c.checkWait(first, second, time.Second)
	c.checkWait(second, third, 2*time.Second)

	conn, _ := c.subscribed()
	c.waitForOutput("Subscribed to the following events:")
	c.refusals <- http.StatusServiceUnavailable
	dropped := time.Now()
	conn.Close()
	fourth := c.attempt()
	c.checkWait(dropped, fourth, time.Second)
	c.checkWait(fourth, c.attempt(), time.Second)
}

func TestDoublesTheDelayUpToAMinute(t *testing.T) {
	for count, want := range map[int]time.Duration{
		1:       time.Second,
		2:       2 * time.Second,
		6:       32 * time.Second,
		7:       time.Minute,
		1000000: time.Minute,
	} {
		if got := retryDelay(count); got != want {
			t.Errorf("retryDelay(%d) = %s, want %s", count, got, want)
		}
	}
}

// Scenario 14
func TestReconnectsAtAnInterval(t *testing.T) {
	c := newClient(t)
	c.env[setReconnectInterval] = "2s"
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")

	conn, requests := c.subscribed()
	c.checkPositions(requests, created+" 2026-01-02T03:00:00.000Z", updated+" "+from)
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.sendEvent(conn, created, "end", "2026-01-02T03:10:00.001Z")
	c.waitForHandled("end")
	c.checkHandled("a", 1)
}

// Scenario 15
func TestWaitsForTheEventInProgressBeforeSubscribingAgain(t *testing.T) {
	c := newClient(t)
	c.control("block", "a")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.waitForOutput("started a\n")
	conn.Close()
	c.checkNoConnection(2*time.Second, "The client connected before the event was handled")
	c.release("block", "a")

	_, requests := c.subscribed()
	c.checkPositions(requests, created+" 2026-01-02T03:00:00.000Z", updated+" "+from)
}

// Scenario 16
func TestWaitsLongerAfterEachFailureOfTheSameEvent(t *testing.T) {
	c := newClient(t)
	c.env["EVENTS"] = created + "," + updated + "," + project
	c.control("fail", "a")
	c.control("fail", "b")
	c.start()

	for _, test := range []struct {
		id    string
		delay time.Duration
	}{{"a", 1}, {"b", 1}, {"a", 2}, {"b", 2}} {
		conn, _ := c.subscribed()

		for len(c.attempts) > 0 {
			<-c.attempts
		}

		c.sendEvent(conn, project, "other", "2026-01-02T00:00:00.000Z")
		c.sendEvent(conn, map[string]string{"a": created, "b": updated}[test.id], test.id, "2026-01-02T03:10:00.000Z")
		c.checkWait(time.Now(), c.attempt(), test.delay*time.Second)
	}
}

func TestReplaysAnEventAfterAPanic(t *testing.T) {
	c := newClient(t)
	c.control("panic", "a")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")

	conn, requests := c.subscribed()
	c.waitForOutput("panic of a")
	c.checkPositions(requests, created+","+updated+" "+from)
	c.release("panic", "a")
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.waitForHandled("a")
}

// The events after the failed one are later than the position of neither type, so each has to move it
func TestReplaysTheEventsQueuedAfterAFailedOne(t *testing.T) {
	c := newClient(t)
	position := "2026-01-02T03:00:00.000Z "
	handled := "2026-01-02T03:10:00.000Z hash "
	c.store(position + created + "\n" + position + updated + "\n" + handled + created + "\n" + handled + updated + "\n")
	c.control("block", "a")
	c.control("fail", "a")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T02:00:00.000Z")
	c.sendEvent(conn, updated, "b", "2026-01-02T01:00:00.000Z")
	c.waitForOutput("started a\n")
	c.sendHeartbeat(conn)
	c.release("block", "a")

	_, requests := c.subscribed()
	c.checkHandled("b", 0)
	c.checkPositions(requests, created+" 2026-01-02T01:59:59.999Z", updated+" 2026-01-02T00:59:59.999Z")
}

// The server does not replay it
func TestHandlesAnEventWithoutATimestampQueuedAfterAFailedOne(t *testing.T) {
	c := newClient(t)
	c.control("block", "a")
	c.control("fail", "a")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.send(conn, message{"method": created, "params": message{"id": "b"}})
	c.sendEvent(conn, created, "c", "2026-01-02T03:10:00.001Z")
	c.waitForOutput("started a\n")
	c.sendHeartbeat(conn)
	c.release("block", "a")

	c.subscribed()
	c.checkHandled("b", 1)
	c.checkHandled("c", 0)
}

// Scenarios 17 and 18
func TestAsksLastForAnEventTypeThatFailedTwiceUntilItSucceeds(t *testing.T) {
	c := newClient(t)
	c.env["EVENTS"] = updated + "," + created
	c.control("fail", "update")
	c.start()

	conn, requests := c.subscribed()
	c.checkOrder(requests, updated+","+created)
	c.sendEvent(conn, updated, "update", "2026-01-02T03:10:00.000Z")

	conn, requests = c.subscribed()
	c.checkOrder(requests, updated+","+created)
	c.sendEvent(conn, updated, "update", "2026-01-02T03:10:00.000Z")

	conn, requests = c.subscribed()
	c.checkOrder(requests, created, updated)
	c.release("fail", "update")
	c.sendEvent(conn, created, "creation", "2026-01-02T03:10:00.000Z")
	c.sendEvent(conn, updated, "update", "2026-01-02T03:10:00.000Z")
	c.waitForHandled("update")
	conn.Close()

	_, requests = c.subscribed()
	c.checkOrder(requests, updated+","+created)
}

// Scenario 19
func TestAsksFirstForEachOtherEventTypeInTurn(t *testing.T) {
	c := newClient(t)
	c.env["EVENTS"] = created + "," + updated + "," + project
	c.store("2026-01-02T03:00:00.000Z " + created + "\n2026-01-02T03:00:00.000Z " + updated +
		"\n2026-01-03T03:00:00.000Z " + project + "\n")
	c.control("fail", "a")
	c.start()

	for _, order := range [][]string{
		{created + "," + updated, project},
		{created + "," + updated, project},
		{created, project, updated},
		{project, created, updated},
	} {
		conn, requests := c.subscribed()
		c.checkOrder(requests, order...)
		c.sendEvent(conn, updated, "a", "2026-01-02T03:10:00.000Z")
	}
}

// Scenario 20
func TestRestoresTheOrderWhenAFailedEventIsReplayedWithOtherFields(t *testing.T) {
	c := newClient(t)
	c.env["EVENTS"] = updated + "," + created
	c.control("fail", "a")
	c.start()

	for i := 0; i < 2; i++ {
		conn, _ := c.subscribed()
		c.sendEvent(conn, updated, "a", "2026-01-02T03:10:00.000Z")
	}

	conn, requests := c.subscribed()
	c.checkOrder(requests, created, updated)
	c.sendEvent(conn, updated, "changed", "2026-01-02T03:10:00.000Z")
	c.waitForHandled("changed")
	conn.Close()

	_, requests = c.subscribed()
	c.checkOrder(requests, updated, created)
}

// Scenario 21
func TestKeepsTheStoredPositionsWhenTheNewOnesCannotBeWritten(t *testing.T) {
	c := newClient(t)
	c.diskFull = true
	before := created + "," + updated + " 2026-01-02T03:04:05.678Z"
	c.store("2026-01-02T03:04:05.678Z " + created + "\n2026-01-02T03:04:05.678Z " + updated + "\n")

	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-03T03:04:05.678Z")
	c.waitForOutput("write .replay_timestamp: ")
	conn.Close()

	// The client still has the position itself, until it stops
	_, requests := c.subscribed()
	c.checkPositions(requests, created+" 2026-01-03T02:54:05.678Z", updated+" 2026-01-02T03:04:05.678Z")
	c.stop()

	c.diskFull = false
	c.start()
	conn, requests = c.subscribed()
	c.checkPositions(requests, before)
	c.sendEvent(conn, created, "a", "2026-01-03T03:04:05.678Z")
	c.waitForStored("2026-01-03T02:54:05.678Z " + created)
}

func TestStoresAgainAfterAFailedWrite(t *testing.T) {
	c := newClient(t)
	path := filepath.Join(c.directory, ".replay_timestamp")

	// Opening a directory to write to it fails for every user
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}

	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.waitForHandled("a")

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	// Skipping an event changes nothing, but stores what could not be stored before
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.waitForStored("2026-01-02T03:00:00.000Z " + created)
}

func TestShortensTheStoredFile(t *testing.T) {
	c := newClient(t)
	position := "2026-01-02T03:00:00.000Z "
	c.store(position + created + "\n" + position + updated + "\n" +
		strings.Repeat("2026-01-02T03:01:00.000Z hash "+created+"\n", 50))
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-03T03:10:00.000Z")
	c.waitForStored("2026-01-03T03:00:00.000Z " + created)
	c.sendEvent(conn, created, "b", "2026-01-03T03:10:00.000Z")
	c.waitForHandled("b")

	if stored := c.stored(); strings.Contains(stored, " hash ") || strings.HasSuffix(stored, " ") {
		t.Errorf("stored %q", stored)
	}
}

// The file can be a link to a volume, or mounted on its own, so it must not be replaced by another
func TestStoresThePositionsThroughASymbolicLink(t *testing.T) {
	c := newClient(t)
	target := filepath.Join(t.TempDir(), "position")

	if err := os.WriteFile(target, []byte("2026-01-02T03:04:05.678Z"), 0600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, filepath.Join(c.directory, ".replay_timestamp")); err != nil {
		t.Fatal(err)
	}

	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-03T03:04:05.678Z")
	c.waitForStored("2026-01-03T02:54:05.678Z " + created)

	stored, err := os.ReadFile(target)

	if err != nil {
		t.Fatal(err)
	}

	want := "2026-01-03T02:54:05.678Z " + created + "\n2026-01-02T03:04:05.678Z " + updated + "\n"

	if !strings.HasPrefix(string(stored), want) {
		t.Errorf("stored %q in the target of the link, want it to start with %q", stored, want)
	}
}

// Scenario 22
func TestReplaysTheFirstEventWhenTheClientStopsDuringIt(t *testing.T) {
	c := newClient(t)
	c.control("block", "a")
	c.start()
	conn, _ := c.subscribed()
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.waitForOutput("started a\n")
	c.stop()

	// Without a stored position, this would be used
	c.env["FROM"] = "2026-02-01T00:00:00.000Z"
	c.release("block", "a")
	c.start()
	conn, requests := c.subscribed()
	c.checkPositions(requests, created+","+updated+" "+from)
	c.sendEvent(conn, created, "a", "2026-01-02T03:10:00.000Z")
	c.waitForHandled("a")
}

// Scenario 23
func TestReplaysFromAStoredTimestampWithoutAnEventType(t *testing.T) {
	for _, stored := range []string{"2026-01-02T03:04:05.678Z", "2026-01-02 03:04:05.678Z\n"} {
		stored := stored

		t.Run(stored, func(t *testing.T) {
			c := newClient(t)
			c.store(stored)
			c.start()
			_, requests := c.subscribed()
			c.checkPositions(requests, created+","+updated+" 2026-01-02T03:04:05.678Z")
		})
	}
}

// Scenario 24
func TestLimitsAStoredPositionToThePresentTimeWithoutAHandledEvent(t *testing.T) {
	c := newClient(t)
	position := now().Add(time.Hour).Format(timestampFormat)
	handled := now().Add(70 * time.Minute).Format(timestampFormat)
	c.store(position + " " + created + "\n" + position + " " + updated + "\n" + handled + " hash " + created + "\n")
	c.start()
	_, requests := c.subscribed()

	if requests[0].events != created || requests[0].from != position {
		t.Errorf("first request = %v, want position %s", requests[0], position)
	}

	limited, _ := parseTimestamp(requests[1].from)

	if requests[1].events != updated || limited.After(time.Now()) || time.Since(limited) > time.Minute {
		t.Errorf("second request = %v, want the present time", requests[1])
	}
}

func TestLimitsAStoredTimestampWithoutAnEventTypeToThePresentTime(t *testing.T) {
	c := newClient(t)
	c.store(now().Add(time.Hour).Format(timestampFormat))
	c.start()
	_, requests := c.subscribed()

	if limited, _ := parseTimestamp(requests[0].from); limited.After(time.Now()) || time.Since(limited) > time.Minute {
		t.Errorf("request = %v, want the present time", requests[0])
	}
}

func TestReplaysFromFROMWithoutAValidStoredPosition(t *testing.T) {
	for name, test := range map[string]struct {
		stored string
		want   []string
	}{
		"one type": {"2026-01-02T03:04:05.678Z " + created + "\n", []string{created + " 2026-01-02T03:04:05.678Z", updated + " " + from}},
		"invalid":  {"not a timestamp", []string{created + "," + updated + " " + from}},
		"empty":    {"", []string{created + "," + updated + " " + from}},
	} {
		test := test

		t.Run(name, func(t *testing.T) {
			c := newClient(t)
			c.env["FROM"] = "2026-01-01 02:00:00+0200"
			c.store(test.stored)
			c.start()
			_, requests := c.subscribed()
			c.checkPositions(requests, test.want...)
		})
	}
}

func TestReplaysFromTheFirstStartWhenNoEventWasHandled(t *testing.T) {
	c := newClient(t)
	delete(c.env, "FROM")
	c.start()
	_, first := c.subscribed()
	position, ok := parseTimestamp(first[0].from)

	if age := time.Since(position); !ok || age < 10*time.Minute || age > 11*time.Minute {
		t.Errorf("from = %s, want ten minutes ago", first[0].from)
	}

	c.waitForStored(first[0].from + " " + updated)
	c.stop()
	c.start()
	_, second := c.subscribed()
	c.checkPositions(second, created+","+updated+" "+first[0].from)
}

// A restart can then read them again
func TestKeepsStoredPositionsThatCannotBeRead(t *testing.T) {
	c := newClient(t)
	delete(c.env, "FROM")
	content := "2026-01-02T03:04:05.678Z " + created + "\n2026-01-02T03:04:05.678Z " + updated + "\n"
	c.store(content)
	path := filepath.Join(c.directory, ".replay_timestamp")

	if err := os.Chmod(path, 0200); err != nil {
		t.Fatal(err)
	}

	if _, err := os.ReadFile(path); err == nil {
		t.Skip("This user can read a file without permission to")
	}

	c.start()
	conn, _ := c.subscribed()
	c.sendHeartbeat(conn)

	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}

	if stored := c.stored(); stored != content {
		t.Errorf("stored %q, want %q", stored, content)
	}
}

func TestHandlesEveryEventWithoutAValidTimestamp(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.subscribed()

	for _, timestamp := range []interface{}{nil, "yesterday", 5} {
		for i := 0; i < 2; i++ {
			c.send(conn, message{"method": created, "params": message{"id": "a", "timestamp": timestamp}})
		}
	}

	c.send(conn, message{"method": created})
	c.sendEvent(conn, updated, "end", "2026-01-02T03:10:00.000Z")
	c.waitForHandled("end")
	c.checkHandled("a", 6)
	conn.Close()

	_, requests := c.subscribed()
	c.checkPositions(requests, created+" "+from, updated+" 2026-01-02T03:00:00.000Z")
}

func TestReconnectsOnceWhenTheHeartbeatStops(t *testing.T) {
	c := newClient(t)
	c.env[setHeartbeatTimeout] = "2s"
	c.start()
	c.subscribed()
	c.subscribed()
	c.waitForOutput("No heartbeat received - closing the connection")

	// Shorter than the heartbeat timeout, after which the client is right to connect again
	c.checkNoConnection(time.Second, "The client connected twice after one heartbeat timeout")
}

func TestHandlesAnEventThatTakesLongerThanTheHeartbeatTimeoutToArrive(t *testing.T) {
	c := newClient(t)
	c.env[setHeartbeatTimeout] = "1s"
	c.start()
	conn, _ := c.subscribed()
	c.sendSlowly(conn, created, "a", "2026-01-02T03:10:00.000Z", 2500*time.Millisecond)
	c.waitForHandled("a")

	if strings.Contains(c.output.String(), "No heartbeat received") {
		c.fail("The client closed the connection while the event arrived")
	}

	// Nothing more arrives
	c.waitForOutput("No heartbeat received - closing the connection")
}

// The server closes a connection without a reply for too long, and its heartbeat waits behind the event
func TestRepliesToTheServerWhileAnEventArrives(t *testing.T) {
	c := newClient(t)
	c.env[setReplyInterval] = "400ms"
	c.start()
	conn, _ := c.subscribed()
	c.sendSlowly(conn, created, "a", "2026-01-02T03:10:00.000Z", 2*time.Second)
	c.send(conn, message{"method": "heartbeat", "id": "heartbeat"})
	early := 0

	for {
		reply := c.receive(conn)
		result, _ := reply["result"].(string)

		if _, ok := parseTimestamp(result); !ok {
			c.fail(fmt.Sprint("Not a reply with a timestamp: ", reply))
		}

		if reply["id"] == "heartbeat" {
			break
		}

		if id, found := reply["id"]; !found || id != nil {
			c.fail(fmt.Sprint("Not a reply with a null ID: ", reply))
		}

		early++
	}

	if early < 2 || early > 6 {
		c.fail(fmt.Sprintf("The client sent %d replies while the event arrived", early))
	}

	c.waitForHandled("a")
}

func TestRepliesToTheServerWhileNothingArrives(t *testing.T) {
	c := newClient(t)
	c.env[setReplyInterval] = "1s"
	c.start()
	conn, _ := c.subscribed()
	c.sendHeartbeat(conn)
	last := time.Now()

	for i := 0; i < 2; i++ {
		if reply := c.receive(conn); reply["result"] == nil || reply["id"] != nil {
			c.fail(fmt.Sprint("Not a reply with a null ID: ", reply))
		}

		c.checkWait(last, time.Now(), time.Second)
		last = time.Now()
	}
}

type message map[string]interface{}

// A connection the client made to the mock server
type connection struct {
	*websocket.Conn
	request *http.Request
}

// Output of the client, which is read while the client still writes to it
type output struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mutex.Lock()
	defer o.mutex.Unlock()

	return o.buffer.Write(p)
}

func (o *output) String() string {
	o.mutex.Lock()
	defer o.mutex.Unlock()

	return o.buffer.String()
}

type client struct {
	t           *testing.T
	directory   string
	env         map[string]string
	connections chan connection
	// How the server answers the next attempts to connect: with a status, or not at all when it is 0
	refusals chan int
	// When the client tried to connect
	attempts chan time.Time
	// Lets the client open files but not write to them
	diskFull bool
	output   output
	exited   chan struct{}
	exitCode int
	// Ends the client, which can then be started again
	stop func()
}

// Starts the mock server, and prepares a client that connects to it
func newClient(t *testing.T) *client {
	t.Parallel()

	c := &client{
		t: t,
		// The client stores .replay_timestamp in its working directory
		directory:   t.TempDir(),
		connections: make(chan connection, 10),
		refusals:    make(chan int, 10),
		attempts:    make(chan time.Time, 100),
	}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.attempts <- time.Now()

		select {
		case status := <-c.refusals:
			if status == 0 {
				<-r.Context().Done()
			} else {
				w.WriteHeader(status)
			}

			return
		default:
		}

		upgrader := websocket.Upgrader{}
		conn, err := upgrader.Upgrade(w, r, nil)

		if err == nil {
			c.connections <- connection{conn, r}
		}
	}))
	t.Cleanup(server.Close)

	address, err := url.Parse(server.URL)

	if err != nil {
		t.Fatal(err)
	}

	// The client always connects using TLS, so give it the certificate of the server to trust
	certificate := filepath.Join(t.TempDir(), "cert.pem")
	block := &pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}

	if err := os.WriteFile(certificate, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}

	// Not the environment of the shell, which can hold credentials for an integration
	c.env = map[string]string{
		runClient:       "1",
		"SSL_CERT_FILE": certificate,
		"HOSTNAME":      address.Hostname(),
		"PORT":          address.Port(),
		"EVENTS":        "vulnerability-created, vulnerability-updated",
		"X_SSAPI_KEY":   apiKey,
		"FROM":          from,
	}

	return c
}

func (c *client) start() {
	c.t.Helper()

	executable, err := os.Executable()

	if err != nil {
		c.t.Fatal(err)
	}

	cmd := exec.Command(executable)

	if c.diskFull {
		// A file size limit of 0 fails every write to a file, but not to the pipe of the output
		cmd = exec.Command("/bin/sh", "-c", `ulimit -f 0; exec "$0"`, executable)
	}

	cmd.Dir = c.directory
	cmd.Stdout = &c.output
	cmd.Stderr = &c.output

	for name, value := range c.env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}

	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}

	exited := make(chan struct{})
	c.exited = exited

	go func() {
		cmd.Wait()
		c.exitCode = cmd.ProcessState.ExitCode()
		close(exited)
	}()

	// Runs before the server stops and the directory is removed, which the client still uses
	c.stop = func() {
		cmd.Process.Kill()
		<-exited
	}
	c.t.Cleanup(c.stop)
}

func (c *client) fail(reason string) {
	c.t.Helper()
	c.t.Fatalf("%s. Output of the client:\n%s", reason, c.output.String())
}

// A crash also ends the client with another code
func (c *client) waitForExit(code int) {
	c.t.Helper()

	select {
	case <-c.exited:
		if c.exitCode != code {
			c.fail(fmt.Sprintf("The client exited with code %d, not %d", c.exitCode, code))
		}
	case <-time.After(timeout):
		c.fail("Timed out waiting for the client to exit")
	}
}

func (c *client) waitForOutput(text string) {
	c.t.Helper()

	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); {
		if strings.Contains(c.output.String(), text) {
			return
		}

		select {
		case <-c.exited:
			// The output is complete once the client has exited
			if !strings.Contains(c.output.String(), text) {
				c.fail("The client exited without printing: " + text)
			}
			return
		case <-time.After(10 * time.Millisecond):
		}
	}

	c.fail("Timed out waiting for the client to print: " + text)
}

func (c *client) accept() connection {
	c.t.Helper()

	select {
	case conn := <-c.connections:
		c.t.Cleanup(func() { conn.Close() })
		return conn
	case <-c.exited:
		c.fail("The client exited instead of connecting")
	case <-time.After(timeout):
		c.fail("Timed out waiting for the client to connect")
	}

	return connection{}
}

// A subscribe request of the client
type subscription struct {
	id     string
	events string
	from   string
}

// Waits for the next message from the client, which has to be a subscribe request
func (c *client) subscription(conn connection) subscription {
	c.t.Helper()

	request := c.receive(conn)
	params, _ := request["params"].(map[string]interface{})
	events, _ := params["events"].([]interface{})
	id, _ := request["id"].(string)
	from, _ := params["from"].(string)

	if request["method"] != "subscribe" {
		c.fail(fmt.Sprint("Not a subscribe request: ", request))
	}

	var names []string

	for _, event := range events {
		names = append(names, event.(string))
	}

	return subscription{id, strings.Join(names, ","), from}
}

func (c *client) confirm(conn connection, s subscription) {
	c.t.Helper()
	c.send(conn, message{"id": s.id, "result": strings.Split(s.events, ",")})
}

func (c *client) refuse(conn connection, s subscription, code int) {
	c.t.Helper()
	c.send(conn, message{"id": s.id, "error": message{"code": code, "message": "refused"}})
}

// Waits for the client to connect and to subscribe to every event type, in one or more requests.
// Returns the requests in the order they were sent, once each is confirmed.
func (c *client) subscribed() (connection, []subscription) {
	c.t.Helper()

	conn := c.accept()
	var requests []subscription

	for wanted, got := len(strings.Split(c.env["EVENTS"], ",")), 0; got < wanted; {
		request := c.subscription(conn)
		got += len(strings.Split(request.events, ","))
		requests = append(requests, request)
		c.confirm(conn, request)
	}

	return conn, requests
}

// Checks the event types and positions of the requests, each as "types from", without regard to their order
func (c *client) checkPositions(requests []subscription, want ...string) {
	c.t.Helper()

	got := make([]string, 0, len(requests))

	for _, request := range requests {
		got = append(got, request.events+" "+request.from)
	}

	sort.Strings(got)
	sort.Strings(want)

	if !reflect.DeepEqual(got, want) {
		c.t.Fatalf("requests = %q, want %q. Output of the client:\n%s", got, want, c.output.String())
	}
}

func (c *client) checkOrder(requests []subscription, want ...string) {
	c.t.Helper()

	var got []string

	for _, request := range requests {
		got = append(got, request.events)
	}

	if !reflect.DeepEqual(got, want) {
		c.t.Fatalf("order of the requests = %q, want %q. Output of the client:\n%s", got, want, c.output.String())
	}
}

// Sends an event whose ID is used by the files that control the handler: see handle()
func (c *client) sendEvent(conn connection, method string, id string, timestamp string) {
	c.t.Helper()
	c.send(conn, message{"method": method, "params": message{"id": id, "timestamp": timestamp}})
}

// Sends an event as one message that arrives in parts over some time, as on a slow link
func (c *client) sendSlowly(conn connection, method string, id string, timestamp string, duration time.Duration) {
	c.t.Helper()

	const parts = 25
	data, err := json.Marshal(message{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  message{"id": id, "timestamp": timestamp, "padding": strings.Repeat("x", 1000)},
	})

	if err != nil {
		c.t.Fatal(err)
	}

	// The header of a final text frame with a length of 16 bits
	frame := append([]byte{0x81, 126, byte(len(data) >> 8), byte(len(data))}, data...)

	for i := 0; i < parts; i++ {
		if _, err := conn.UnderlyingConn().Write(frame[len(frame)*i/parts : len(frame)*(i+1)/parts]); err != nil {
			c.fail("Could not send to the client: " + err.Error())
		}

		time.Sleep(duration / parts)
	}
}

// Sends a number of different events, and returns the ID of the last
func (c *client) sendEvents(conn connection, count int) string {
	c.t.Helper()

	start := time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)
	id := ""

	for i := 0; i < count; i++ {
		id = fmt.Sprint("event", i)
		c.sendEvent(conn, created, id, start.Add(time.Duration(i)*time.Millisecond).Format(timestampFormat))
	}

	return id
}

func (c *client) waitForHandled(id string) {
	c.t.Helper()
	c.waitForOutput("handled " + id + "\n")
}

func (c *client) checkHandled(id string, want int) {
	c.t.Helper()

	if got := strings.Count(c.output.String(), "handled "+id+"\n"); got != want {
		c.fail(fmt.Sprintf("Event %s was handled %d times, not %d", id, got, want))
	}
}

// Makes the handler act on an event until release() is called: "fail", "panic" or "block"
func (c *client) control(action string, id string) {
	c.t.Helper()

	if err := os.WriteFile(filepath.Join(c.directory, action+"-"+id), nil, 0600); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) release(action string, id string) {
	c.t.Helper()

	if err := os.Remove(filepath.Join(c.directory, action+"-"+id)); err != nil {
		c.t.Fatal(err)
	}
}

// Checks that nothing arrives from the client for some time
func (c *client) checkNoConnection(wait time.Duration, reason string) {
	c.t.Helper()

	select {
	case <-c.connections:
		c.fail(reason)
	case <-c.exited:
		c.fail("The client exited")
	case <-time.After(wait):
	}
}

// Waits for the client to try to connect, and returns when it did
func (c *client) attempt() time.Time {
	c.t.Helper()

	select {
	case at := <-c.attempts:
		return at
	case <-c.exited:
		c.fail("The client exited instead of connecting")
	case <-time.After(timeout):
		c.fail("Timed out waiting for the client to connect")
	}

	return time.Time{}
}

// The upper limit leaves room for a busy machine, and is below the next wait
func (c *client) checkWait(start time.Time, end time.Time, want time.Duration) {
	c.t.Helper()

	if wait := end.Sub(start); wait < want-50*time.Millisecond || wait > want+want*9/10 {
		c.fail(fmt.Sprintf("The client waited %s, not %s", wait, want))
	}
}

// Sends a heartbeat, and checks that the reply is the next message from the client
func (c *client) sendHeartbeat(conn connection) {
	c.t.Helper()
	c.send(conn, message{"method": "heartbeat", "id": "heartbeat"})

	if reply := c.receive(conn); reply["id"] != "heartbeat" {
		c.t.Fatalf("not a reply to the heartbeat: %v", reply)
	}
}

func (c *client) store(content string) {
	c.t.Helper()

	if err := os.WriteFile(filepath.Join(c.directory, ".replay_timestamp"), []byte(content), 0600); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) stored() string {
	c.t.Helper()

	content, err := os.ReadFile(filepath.Join(c.directory, ".replay_timestamp"))

	if err != nil {
		c.t.Fatal(err)
	}

	return string(content)
}

func (c *client) waitForStored(text string) {
	c.t.Helper()

	var stored []byte

	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		stored, _ = os.ReadFile(filepath.Join(c.directory, ".replay_timestamp"))

		if strings.Contains(string(stored), text) {
			return
		}
	}

	c.t.Fatalf("Timed out waiting for %q to be stored, last read %q", text, stored)
}

func (c *client) receive(conn connection) message {
	c.t.Helper()

	var received message
	conn.SetReadDeadline(time.Now().Add(timeout))

	if err := conn.ReadJSON(&received); err != nil {
		c.fail("No message from the client: " + err.Error())
	}

	return received
}

func (c *client) send(conn connection, m message) {
	c.t.Helper()

	m["jsonrpc"] = "2.0"

	if err := conn.WriteJSON(m); err != nil {
		c.fail("Could not send to the client: " + err.Error())
	}
}
