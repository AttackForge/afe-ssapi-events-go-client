package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Runs the client as a child process against a local mock of the Events API.
// The made-up events reach notification(), so any integration code there runs on them.

const (
	runClient           = "SSAPI_EVENTS_TEST_RUN_CLIENT"
	setHeartbeatTimeout = "SSAPI_EVENTS_TEST_HEARTBEAT_TIMEOUT"
	setResubscribe      = "SSAPI_EVENTS_TEST_RESUBSCRIBE_INTERVAL"
	setResponseTimeout  = "SSAPI_EVENTS_TEST_RESPONSE_TIMEOUT"
	apiKey              = "test-key"
	from                = "2026-01-01T00:00:00.000Z"
	created             = "vulnerability-created"
	updated             = "vulnerability-updated"
	timeout             = 15 * time.Second
)

// The child process is this test binary, started again with runClient set
func TestMain(m *testing.M) {
	if os.Getenv(runClient) != "" {
		setDuration(&heartbeatTimeout, setHeartbeatTimeout)
		setDuration(&resubscribeInterval, setResubscribe)
		setDuration(&responseTimeout, setResponseTimeout)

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

func TestExitsWhenARequiredVariableIsMissing(t *testing.T) {
	for _, name := range []string{"HOSTNAME", "EVENTS", "X_SSAPI_KEY"} {
		name := name

		t.Run(name, func(t *testing.T) {
			c := newClient(t)
			delete(c.env, name)
			c.start()

			c.waitForExit()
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

			c.waitForExit()
			c.waitForOutput(test.output)
		})
	}
}

func TestSendsTheAPIKeyAndSubscribesToTheEvents(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, subscription := c.acceptSubscription()

	if path := conn.request.URL.Path; path != "/api/ss/events" {
		t.Errorf("path = %q", path)
	}

	if key := conn.request.Header.Get("X-SSAPI-KEY"); key != apiKey {
		t.Errorf("X-SSAPI-KEY = %q, want %q", key, apiKey)
	}

	if subscription["jsonrpc"] != "2.0" || subscription["method"] != "subscribe" {
		t.Errorf("not a subscribe request: %v", subscription)
	}

	want := message{
		"events": []interface{}{"vulnerability-created", "vulnerability-updated"},
		"from":   from,
	}

	if !reflect.DeepEqual(subscription["params"], map[string]interface{}(want)) {
		t.Errorf("params = %v, want %v", subscription["params"], want)
	}

	c.waitForOutput("Subscribed to the following events:")
}

func TestDoesNotConnectWhenTheCertificateIsNotTrusted(t *testing.T) {
	c := newClient(t)
	delete(c.env, "SSL_CERT_FILE")
	c.start()

	c.waitForOutput("x509: ")

	select {
	case <-c.connections:
		c.fail("The client connected to a server it does not trust")
	default:
	}
}

func TestExitsWhenTheSubscriptionIsRejected(t *testing.T) {
	c := newClient(t)
	c.start()
	conn := c.accept()
	id := c.receive(conn)["id"].(string)

	c.send(conn, message{"id": id, "error": message{"code": -32000, "message": "rejected"}})

	c.waitForExit()
	c.waitForOutput("Subscription request " + id + " failed")
}

func TestExitsWhenTheSubscriptionIsNotAnswered(t *testing.T) {
	c := newClient(t)
	c.env[setResponseTimeout] = "500ms"
	c.start()
	id := c.receive(c.accept())["id"].(string)

	c.waitForExit()
	c.waitForOutput("Subscription request " + id + " timed out - exiting")
}

// The replay for one request can be sent before the response to the next
func TestWaitsForAResponseBehindEvents(t *testing.T) {
	c := newClient(t)
	c.env[setResponseTimeout] = "2s"
	c.store("2026-01-02T03:00:00.000Z " + created + "\n2026-01-03T03:00:00.000Z " + updated + "\n")
	c.start()
	conn := c.accept()
	first, second := c.receive(conn), c.receive(conn)
	c.send(conn, message{"id": first["id"], "result": []string{created}})

	// Longer than the timeout in total
	for i := 0; i < 6; i++ {
		time.Sleep(500 * time.Millisecond)
		c.sendEvent(conn, created, "2026-01-02T04:00:00.000Z")
	}

	c.send(conn, message{"id": second["id"], "result": []string{updated}})
	c.waitForOutput("Subscribed to the following events: [" + updated + "]")
}

func TestAnswersAHeartbeat(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.acceptSubscription()

	c.send(conn, message{"method": "heartbeat", "id": "heartbeat-1"})
	reply := c.receive(conn)

	if reply["jsonrpc"] != "2.0" || reply["id"] != "heartbeat-1" {
		t.Errorf("not a reply to the heartbeat: %v", reply)
	}

	result, _ := reply["result"].(string)

	if _, err := time.Parse(time.RFC3339, result); err != nil {
		t.Errorf("result is not a timestamp: %v", err)
	}
}

// Relies on notification() printing the event
func TestDeliversAnEventToNotification(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.acceptSubscription()

	params := message{
		"timestamp":     "2026-01-02T03:04:05.678Z",
		"vulnerability": message{"id": "example"},
	}
	c.send(conn, message{"method": "vulnerability-created", "params": params})

	want, err := json.MarshalIndent(params, "", "  ")

	if err != nil {
		t.Fatal(err)
	}

	c.waitForOutput("method: vulnerability-created\n")
	c.waitForOutput(string(want))
}

// Earlier versions stored one timestamp, for all event types
func TestReplaysFromAStoredTimestampWithoutAnEventType(t *testing.T) {
	for _, stored := range []string{"2026-01-02T03:04:05.678Z", "2026-01-02 03:04:05.678Z\n"} {
		c := newClient(t)
		c.store(stored)
		c.start()
		_, positions := c.acceptPositions()
		c.checkPositions(positions, "2026-01-02T03:04:05.678Z", "2026-01-02T03:04:05.678Z")
	}
}

func TestReplaysFromFROMWithoutAValidStoredPosition(t *testing.T) {
	position := "2026-01-02T03:04:05.678Z"

	for stored, want := range map[string]string{
		position + " " + created + "\n": position,
		"not a timestamp":               "2026-01-01T00:00:00.000Z",
	} {
		c := newClient(t)
		c.env["FROM"] = "2026-01-01 02:00:00+0200"
		c.store(stored)
		c.start()
		_, positions := c.acceptPositions()
		c.checkPositions(positions, want, "2026-01-01T00:00:00.000Z")
	}
}

func TestReplaysEachEventTypeFromItsOwnPosition(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.acceptPositions()

	c.sendEvent(conn, created, "2026-01-02T03:04:05.678Z")
	c.sendEvent(conn, updated, "2026-01-03T03:04:05.678Z")
	conn.Close()

	conn, positions := c.acceptPositions()
	c.checkPositions(positions, "2026-01-02T02:54:05.678Z", "2026-01-03T02:54:05.678Z")

	c.sendEvent(conn, updated, "2026-01-04T03:04:05.678Z")
	c.waitForStored("2026-01-04T02:54:05.678Z " + updated)
	c.stop()
	c.start()

	_, positions = c.acceptPositions()
	c.checkPositions(positions, "2026-01-02T02:54:05.678Z", "2026-01-04T02:54:05.678Z")
}

func TestSubscribesAgainAtAnInterval(t *testing.T) {
	c := newClient(t)
	c.env[setResubscribe] = "1s"
	c.start()
	conn, _ := c.acceptPositions()
	c.sendEvent(conn, updated, "2026-01-03T03:04:05.678Z")

	// Not yet
	c.sendHeartbeat(conn)
	time.Sleep(1100 * time.Millisecond)

	c.sendHeartbeat(conn)
	first, second := c.receive(conn), c.receive(conn)
	c.checkFrom(first, from)
	c.checkFrom(second, "2026-01-03T02:54:05.678Z")

	// The client was already subscribed, so it goes on when this fails
	id := second["id"].(string)
	c.send(conn, message{"id": first["id"], "result": []string{created}})
	c.send(conn, message{"id": id, "error": message{"code": -32603, "message": "Internal error"}})
	c.waitForOutput("Subscription request " + id + " failed - trying again later")
	c.sendHeartbeat(conn)
}

// The server can send an event just before it reads the request to subscribe again.
// Relies on notification() printing the event.
func TestRemembersHandledEventsUntilItIsSubscribedAgain(t *testing.T) {
	c := newClient(t)
	c.env[setResubscribe] = "1s"
	c.start()
	conn, _ := c.acceptPositions()

	send := func(name string, timestamp string) {
		c.send(conn, message{"method": created, "params": message{"timestamp": timestamp, "name": name}})
	}

	send("first", "2026-01-02T03:00:00.000Z")
	time.Sleep(1100 * time.Millisecond)
	c.sendHeartbeat(conn)
	requests := []message{c.receive(conn), c.receive(conn)}

	send("live", "2026-01-02T04:00:00.000Z")

	for _, request := range requests {
		c.send(conn, message{"id": request["id"], "result": []string{}})
	}

	// The replay
	send("first", "2026-01-02T03:00:00.000Z")
	send("live", "2026-01-02T04:00:00.000Z")
	send("last", "2026-01-02T04:01:00.000Z")
	c.waitForHandled(conn)

	for _, name := range []string{"first", "live", "last"} {
		if count := strings.Count(c.output.String(), `"name": "`+name+`"`); count != 1 {
			t.Errorf("the %s event was handled %d times, want 1", name, count)
		}
	}

	c.waitForStored("2026-01-02T03:51:00.000Z " + created)
}

func TestReconnectsAndReplaysFromTheLastEvent(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.acceptSubscription()

	c.sendEvent(conn, created, "2026-01-02T03:04:05.678Z")
	conn.Close()

	_, positions := c.acceptPositions()
	c.checkPositions(positions, "2026-01-02T02:54:05.678Z", from)
}

// Relies on notification() printing the event
func TestHandlesEventsPublishedLateAndSkipsThoseHandledBefore(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.acceptPositions()

	send := func(name string, timestamp string) {
		c.send(conn, message{"method": created, "params": message{"timestamp": timestamp, "name": name}})
	}
	sendAll := func() {
		send("late", "2026-01-02T03:00:00.000Z")
		send("equal", "2026-01-02T03:04:05.678Z")
		send("first", "2026-01-02T03:04:05.678Z")
	}

	send("first", "2026-01-02T03:04:05.678Z")
	conn.Close()

	conn, positions := c.acceptPositions()
	c.checkPositions(positions, "2026-01-02T02:54:05.678Z", from)
	sendAll()
	c.waitForHandled(conn)
	before := c.output.String()
	c.stop()
	c.output.reset()
	c.start()

	conn, positions = c.acceptPositions()
	c.checkPositions(positions, "2026-01-02T02:54:05.678Z", from)
	sendAll()
	send("last", "2026-01-02T03:05:00.000Z")
	c.waitForOutput(`"name": "last"`)
	after := c.output.String()

	for _, name := range []string{"first", "late", "equal"} {
		text := `"name": "` + name + `"`

		if count := strings.Count(before, text); count != 1 {
			t.Errorf("the %s event was handled %d times, want 1", name, count)
		}

		if strings.Contains(after, text) {
			t.Errorf("the %s event was handled again after a restart", name)
		}
	}
}

func TestForgetsHandledEventsThatAReplayDoesNotInclude(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.acceptPositions()
	c.sendEvent(conn, created, "2026-01-02T03:00:00.000Z")
	c.sendEvent(conn, updated, "2026-01-02T03:00:00.000Z")
	c.sendEvent(conn, created, "2026-01-02T03:10:00.000Z")
	c.sendHeartbeat(conn)

	stored := c.stored()

	for text, want := range map[string]int{
		"2026-01-02T03:00:00.000Z " + created + "\n": 1,
		"2026-01-02T02:50:00.000Z " + updated + "\n": 1,
		// The handled events
		"2026-01-02T03:00:00.000Z": 2,
		"2026-01-02T03:10:00.000Z": 1,
		"\n":                       4,
	} {
		if count := strings.Count(stored, text); count != want {
			t.Errorf("%q is stored %d times, want %d: %q", text, count, want, stored)
		}
	}
}

// Writing the whole file for every event takes too long when there are many within ten minutes
func TestAddsToTheStoredFileUntilThePositionMovesAMinute(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.acceptPositions()
	c.sendEvent(conn, created, "2026-01-02T03:00:00.000Z")
	c.sendHeartbeat(conn)

	// Lost when the client writes the whole file
	marker := "marker\n"
	c.store(c.stored() + marker)
	c.sendEvent(conn, created, "2026-01-02T03:00:59.000Z")
	c.sendHeartbeat(conn)
	stored := c.stored()

	for _, text := range []string{marker, "2026-01-02T02:50:00.000Z " + created + "\n", "2026-01-02T03:00:59.000Z "} {
		if !strings.Contains(stored, text) {
			t.Errorf("%q is not stored: %q", text, stored)
		}
	}

	c.sendEvent(conn, created, "2026-01-02T03:01:00.000Z")
	c.sendHeartbeat(conn)
	stored = c.stored()

	if !strings.Contains(stored, "2026-01-02T02:51:00.000Z "+created+"\n") || strings.Contains(stored, marker) {
		t.Errorf("the whole file was not written: %q", stored)
	}
}

// Nothing can be added to a file without a line for each position
func TestKeepsAPositionStoredWithoutAnEventType(t *testing.T) {
	c := newClient(t)
	position := "2026-01-02T03:04:05.678Z"
	c.store(position)
	c.start()
	conn, _ := c.acceptPositions()
	c.sendEvent(conn, created, "2026-01-02T03:05:00.000Z")
	c.sendHeartbeat(conn)
	c.stop()
	c.start()

	_, positions := c.acceptPositions()
	c.checkPositions(positions, position, position)
}

// The clock of the client can be ahead of the server when it first subscribes
func TestReplaysAnEventThatIsNotLaterThanThePosition(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.acceptPositions()
	c.sendEvent(conn, created, from)
	conn.Close()

	_, positions := c.acceptPositions()
	c.checkPositions(positions, "2025-12-31T23:59:59.999Z", from)
}

// Relies on notification() printing the event
func TestHandlesEveryEventWithoutAValidTimestamp(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.acceptPositions()

	for _, timestamp := range []interface{}{"invalid", "invalid", nil, nil} {
		c.send(conn, message{"method": created, "params": message{"timestamp": timestamp}})
	}

	c.waitForHandled(conn)
	conn.Close()

	if count := strings.Count(c.output.String(), "method: "+created); count != 4 {
		t.Errorf("handled %d events, want 4", count)
	}

	_, positions := c.acceptPositions()
	c.checkPositions(positions, from, from)
}

func TestKeepsRunningWhenTheConnectionDropsWhileSubscribing(t *testing.T) {
	c := newClient(t)
	c.start()
	conn := c.accept()
	c.receive(conn)
	conn.Close()

	c.acceptSubscription()

	// The dropped request was sent before this wait, which is as long as the subscription timeout
	select {
	case <-c.exited:
		c.fail("The client exited after it subscribed again")
	case <-time.After(5 * time.Second):
	}
}

func TestKeepsTheStoredPositionsWhenTheNewOnesCannotBeWritten(t *testing.T) {
	c := newClient(t)
	c.diskFull = true
	before := "2026-01-02T03:04:05.678Z"
	after := "2026-01-03T02:54:05.678Z"
	c.store(before + " " + created + "\n" + before + " " + updated + "\n")

	c.start()
	conn, _ := c.acceptPositions()
	c.sendEvent(conn, created, "2026-01-03T03:04:05.678Z")
	c.waitForOutput("write .replay_timestamp: ")
	conn.Close()

	// The client still has the position itself, until it stops
	_, positions := c.acceptPositions()
	c.checkPositions(positions, after, before)

	c.stop()
	c.start()
	_, positions = c.acceptPositions()
	c.checkPositions(positions, before, before)
}

// The file can be a link to a volume, or mounted on its own, so it must not be replaced by another
func TestStoresThePositionsThroughASymbolicLink(t *testing.T) {
	c := newClient(t)
	target := filepath.Join(t.TempDir(), "position")
	before := "2026-01-02T03:04:05.678Z"
	after := "2026-01-03T02:54:05.678Z"

	if err := os.WriteFile(target, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, filepath.Join(c.directory, ".replay_timestamp")); err != nil {
		t.Fatal(err)
	}

	c.start()
	conn, _ := c.acceptPositions()
	c.sendEvent(conn, created, "2026-01-03T03:04:05.678Z")
	conn.Close()

	_, positions := c.acceptPositions()
	c.checkPositions(positions, after, before)

	stored, err := os.ReadFile(target)

	if err != nil {
		t.Fatal(err)
	}

	want := before + " " + updated + "\n" + after + " " + created + "\n"

	if !strings.HasPrefix(string(stored), want) {
		t.Errorf("stored %q in the target of the link, want it to start with %q", stored, want)
	}
}

func TestReplaysFromTheFirstSubscriptionWhenNoEventWasHandled(t *testing.T) {
	c := newClient(t)
	delete(c.env, "FROM")
	c.start()
	conn, first := c.acceptSubscription()
	c.waitForOutput("Subscribed to the following events:")
	conn.Close()

	_, second := c.acceptSubscription()
	params, _ := first["params"].(map[string]interface{})
	started, _ := params["from"].(string)
	c.checkFrom(second, started)
}

// A restart can then read them again
func TestKeepsStoredPositionsThatCannotBeRead(t *testing.T) {
	c := newClient(t)
	delete(c.env, "FROM")
	position := "2026-01-02T03:04:05.678Z"
	content := position + " " + created + "\n" + position + " " + updated + "\n"
	c.store(content)
	path := filepath.Join(c.directory, ".replay_timestamp")

	if err := os.Chmod(path, 0200); err != nil {
		t.Fatal(err)
	}

	if _, err := os.ReadFile(path); err == nil {
		t.Skip("This user can read a file without permission to")
	}

	c.start()
	conn, _ := c.acceptPositions()
	c.waitForOutput("Subscribed to the following events:")
	c.sendHeartbeat(conn)

	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}

	if stored := c.stored(); stored != content {
		t.Errorf("stored %q, want %q", stored, content)
	}
}

// Relies on notification() printing the event, which it cannot finish while the output is paused
func TestStoresTheTimestampOnlyAfterTheEventIsHandled(t *testing.T) {
	c := newClient(t)
	resume := make(chan struct{})
	defer close(resume)
	c.output.pauseAfter = "method: vulnerability-created\n"
	c.output.resume = resume
	c.start()
	conn, _ := c.acceptSubscription()

	c.send(conn, message{"method": "vulnerability-created", "params": message{
		"timestamp": "2026-01-02T03:04:05.678Z",
		// More than fits in the pipe that the client prints to
		"description": strings.Repeat("x", 1<<20),
	}})
	c.waitForOutput(c.output.pauseAfter)

	stored, err := os.ReadFile(filepath.Join(c.directory, ".replay_timestamp"))

	if !os.IsNotExist(err) {
		t.Errorf("stored %q while the event was being handled (error: %v)", stored, err)
	}
}

func TestReconnectsOnceWhenTheHeartbeatStops(t *testing.T) {
	c := newClient(t)
	c.env[setHeartbeatTimeout] = "2s"
	c.start()
	c.acceptSubscription()
	c.acceptSubscription()
	c.waitForOutput("No heartbeat received - closing the connection")

	// Shorter than the heartbeat timeout, after which the client is right to connect again
	select {
	case <-c.connections:
		c.fail("The client connected twice after one heartbeat timeout")
	case <-time.After(time.Second):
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
	// Once pauseAfter has been printed, nothing more is read until resume is closed
	pauseAfter string
	resume     chan struct{}
}

func (o *output) Write(p []byte) (int, error) {
	o.mutex.Lock()
	n, err := o.buffer.Write(p)
	pause := o.pauseAfter != "" && strings.Contains(o.buffer.String(), o.pauseAfter)
	o.mutex.Unlock()

	if pause {
		<-o.resume
	}

	return n, err
}

func (o *output) String() string {
	o.mutex.Lock()
	defer o.mutex.Unlock()

	return o.buffer.String()
}

func (o *output) reset() {
	o.mutex.Lock()
	defer o.mutex.Unlock()

	o.buffer.Reset()
}

type client struct {
	t           *testing.T
	directory   string
	env         map[string]string
	connections chan connection
	// Lets the client open files but not write to them
	diskFull  bool
	output    output
	exited    chan struct{}
	exitError error
	// Ends the client, which can then be started again
	stop func()
}

// Starts the mock server, and prepares a client that connects to it
func newClient(t *testing.T) *client {
	c := &client{
		t: t,
		// The client stores .replay_timestamp in its working directory
		directory:   t.TempDir(),
		connections: make(chan connection, 10),
	}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		c.exitError = cmd.Wait()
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

// The client exits with code 0 even after an error, so any other code is a crash
func (c *client) waitForExit() {
	c.t.Helper()

	select {
	case <-c.exited:
		if c.exitError != nil {
			c.fail("The client crashed: " + c.exitError.Error())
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

// Waits for the client to connect and subscribe, and confirms the subscription
func (c *client) acceptSubscription() (connection, message) {
	c.t.Helper()

	conn := c.accept()
	subscription := c.receive(conn)
	params, _ := subscription["params"].(map[string]interface{})
	c.send(conn, message{"id": subscription["id"], "result": params["events"]})

	return conn, subscription
}

// Waits for the client to connect and subscribe to every event type, in one or more requests.
// Returns where the replay of each event type starts.
func (c *client) acceptPositions() (connection, map[string]string) {
	c.t.Helper()

	conn := c.accept()
	positions := make(map[string]string)

	for len(positions) < 2 {
		subscription := c.receive(conn)
		params, _ := subscription["params"].(map[string]interface{})
		events, _ := params["events"].([]interface{})
		start, _ := params["from"].(string)

		for _, event := range events {
			positions[event.(string)] = start
		}

		c.send(conn, message{"id": subscription["id"], "result": events})
	}

	return conn, positions
}

func (c *client) checkPositions(positions map[string]string, wantCreated string, wantUpdated string) {
	c.t.Helper()

	want := map[string]string{created: wantCreated, updated: wantUpdated}

	if !reflect.DeepEqual(positions, want) {
		c.t.Errorf("replay positions = %v, want %v", positions, want)
	}
}

func (c *client) sendEvent(conn connection, method string, timestamp string) {
	c.t.Helper()
	c.send(conn, message{"method": method, "params": message{"timestamp": timestamp}})
}

// Sends a heartbeat, and checks that the reply is the next message from the client
func (c *client) sendHeartbeat(conn connection) {
	c.t.Helper()
	c.send(conn, message{"method": "heartbeat", "id": "heartbeat"})

	if reply := c.receive(conn); reply["id"] != "heartbeat" {
		c.t.Fatalf("not a reply to the heartbeat: %v", reply)
	}
}

// Waits until the client has handled every event sent before this, and all that it printed for them has been
// read. The reply to a heartbeat does not show that the output has been read.
func (c *client) waitForHandled(conn connection) {
	c.t.Helper()

	// Without a timestamp, it does not change what the client stores
	c.send(conn, message{"method": "end-of-events", "params": message{}})
	c.waitForOutput("method: end-of-events\n")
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

func (c *client) checkFrom(subscription message, want string) {
	c.t.Helper()

	params, _ := subscription["params"].(map[string]interface{})

	if params["from"] != want {
		c.t.Errorf("from = %v, want %v", params["from"], want)
	}
}
