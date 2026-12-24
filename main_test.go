package main

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"io"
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
	apiKey              = "test-key"
	from                = "2026-01-01T00:00:00.000Z"
	timeout             = 15 * time.Second
)

// The child process is this test binary, started again with runClient set
func TestMain(m *testing.M) {
	if os.Getenv(runClient) != "" {
		if value := os.Getenv(setHeartbeatTimeout); value != "" {
			duration, err := time.ParseDuration(value)

			if err != nil {
				panic(err)
			}

			heartbeatTimeout = duration
		}

		main()
		return
	}

	os.Exit(m.Run())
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

func TestReplaysFromTheStoredTimestamp(t *testing.T) {
	c := newClient(t)
	timestamp := "2026-01-02T03:04:05.678Z"

	err := os.WriteFile(filepath.Join(c.directory, ".replay_timestamp"), []byte(timestamp), 0600)

	if err != nil {
		t.Fatal(err)
	}

	c.start()
	_, subscription := c.acceptSubscription()
	c.checkFrom(subscription, timestamp)
}

func TestReconnectsAndReplaysFromTheLastEvent(t *testing.T) {
	c := newClient(t)
	c.start()
	conn, _ := c.acceptSubscription()

	timestamp := "2026-01-02T03:04:05.678Z"
	c.send(conn, message{"method": "vulnerability-created", "params": message{"timestamp": timestamp}})
	conn.Close()

	_, subscription := c.acceptSubscription()
	c.checkFrom(subscription, timestamp)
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

// Writing to the stored file itself would lose the timestamp if the client stopped part-way
func TestReplacesTheStoredTimestampInOneStep(t *testing.T) {
	c := newClient(t)
	before := "2026-01-02T03:04:05.678Z"
	after := "2026-01-03T03:04:05.678Z"
	path := filepath.Join(c.directory, ".replay_timestamp")

	if err := os.WriteFile(path, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}

	// Stays open on the original file, which must be left as it was
	original, err := os.Open(path)

	if err != nil {
		t.Fatal(err)
	}

	defer original.Close()

	c.start()
	conn, _ := c.acceptSubscription()
	c.send(conn, message{"method": "vulnerability-created", "params": message{"timestamp": after}})
	conn.Close()

	_, subscription := c.acceptSubscription()
	c.checkFrom(subscription, after)

	content, err := io.ReadAll(original)

	if err != nil {
		t.Fatal(err)
	}

	if string(content) != before {
		t.Errorf("the original file was changed to %q", content)
	}

	entries, err := os.ReadDir(c.directory)

	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 {
		t.Errorf("the client left other files behind: %v", entries)
	}
}

func TestKeepsTheStoredTimestampWhenTheNewOneCannotBeWritten(t *testing.T) {
	// Every write to this device fails, as on a full disk
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("/dev/full is not available")
	}

	c := newClient(t)
	before := "2026-01-02T03:04:05.678Z"
	path := filepath.Join(c.directory, ".replay_timestamp")

	if err := os.WriteFile(path, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("/dev/full", path+".tmp"); err != nil {
		t.Fatal(err)
	}

	c.start()
	conn, _ := c.acceptSubscription()
	c.send(conn, message{"method": "vulnerability-created", "params": message{
		"timestamp": "2026-01-03T03:04:05.678Z",
	}})
	c.waitForOutput("no space left on device")
	conn.Close()

	_, subscription := c.acceptSubscription()
	c.checkFrom(subscription, before)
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

type client struct {
	t           *testing.T
	directory   string
	env         map[string]string
	connections chan connection
	output      output
	exited      chan struct{}
	exitError   error
}

// Starts the mock server, and prepares a client that connects to it
func newClient(t *testing.T) *client {
	c := &client{
		t: t,
		// The client stores .replay_timestamp in its working directory
		directory:   t.TempDir(),
		connections: make(chan connection, 10),
		exited:      make(chan struct{}),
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
	cmd.Dir = c.directory
	cmd.Stdout = &c.output
	cmd.Stderr = &c.output

	for name, value := range c.env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}

	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}

	go func() {
		c.exitError = cmd.Wait()
		close(c.exited)
	}()

	// Runs before the server stops and the directory is removed, which the client still uses
	c.t.Cleanup(func() {
		cmd.Process.Kill()
		<-c.exited
	})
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
