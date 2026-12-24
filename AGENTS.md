# AGENTS.md

Reference Go client for the AttackForge Enterprise Self-Service Events API. Customers clone it and
put their own integration code in `notification()`, so keep it small, readable and easy to modify.
This repository is public: never commit API keys, tenant hostnames or event data.

## Commands

```sh
go build
HOSTNAME="<tenant host>" EVENTS="vulnerability-created,vulnerability-updated" X_SSAPI_KEY="<key>" ./afe-ssapi-events-go-client
go test
go vet ./...
gofmt -l .
```

`main_test.go` runs the client as a child process in a temporary directory, against a mock of the
Events API on localhost. The child process is the test binary, which calls `main()` when
`SSAPI_EVENTS_TEST_RUN_CLIENT` is set. The client always connects with `wss://`, so the tests point
`SSL_CERT_FILE` at the mock's certificate. Go ignores that variable on macOS and Windows, so
there every test that connects to the mock fails.

The tests send made-up events to the real `notification()`, so in a copy with integration code they
run that code too. The client gets only the environment variables the tests set, not those of the
shell. The tests that count or check handled events rely on `notification()` printing them.

The heartbeat timeout is tested with a shorter `heartbeatTimeout`, which the child process sets from
`SSAPI_EVENTS_TEST_HEARTBEAT_TIMEOUT`, and subscribing again with a shorter `resubscribeInterval` from
`SSAPI_EVENTS_TEST_RESUBSCRIBE_INTERVAL`. The wait for the response to a subscribe request is tested with a
shorter `responseTimeout` from `SSAPI_EVENTS_TEST_RESPONSE_TIMEOUT`.

## Configuration

All configuration is through environment variables:

| Variable | Required | Purpose |
| --- | --- | --- |
| `HOSTNAME` | yes | Tenant host, without a scheme. Some environments, such as containers, already set this to the machine name. |
| `EVENTS` | yes | Comma-separated event types to subscribe to |
| `X_SSAPI_KEY` | yes | API key, sent as the `X-SSAPI-KEY` header |
| `PORT` | no | Defaults to 443 |
| `FROM` | no | ISO 8601 timestamp, with a time zone, to replay events from. Used as the client starts, for each event type without a valid position in `.replay_timestamp`, so delete that file first if the client has already subscribed without `FROM`. |

## How it works

The whole client is in `main.go` (`gorilla/websocket` for the connection, `google/uuid` for request
IDs). It speaks JSON-RPC 2.0 over a WebSocket to `/api/ss/events`:

- **Control flow:** `main()` loops on the `action` channel. Other code sends `RECONNECT` or `EXIT` to
  it rather than reconnecting or exiting itself. `EXIT` always ends the process with code 0, even
  after an error.
- **Subscribe:** once connected, the client sends a `subscribe` request with `events` and `from` for
  each different replay position, with the event types that have it. It exits if a request fails or gets
  no response within 5 seconds. Each event starts that wait again, as the response can be behind the events
  replayed for an earlier request. If the connection drops first, it reconnects instead. The server stops
  sending an event type when access to it is lost, and does not start again by itself, so the client
  subscribes again on the first heartbeat after an hour. A failure then is only logged.
- **Events:** messages with a `method` and no `id` are events, and go to `notification(method, params)`.
- **Heartbeat:** the server sends `heartbeat` requests, which the client must answer. After 31
  seconds without one, the client closes the connection. That ends the read in `listen()`, which
  sends the only `RECONNECT`.
- **Reconnect:** a failed dial or a dropped connection triggers a new connection after 1 second.
- **Replay:** each event type has a replay position of its own, which is sent as `from` on the next
  subscribe. With one for all, the other types would move it on while the server is not sending a type, and
  what was missed of that type would be lost. The server replays only events later than `from`, and can
  publish an event after another with a later timestamp, so the position is ten minutes before the
  `params.timestamp` of the latest event, or up to a minute earlier, as it moves on by at least a minute. An
  event that is not later than the position first moves it to 1 ms before that event, where it stays until a
  later event moves it on, as others can be as late. A replay before then repeats the events in between that
  were already forgotten: that is deliberate, as the alternative is to lose events. Events keep their order
  within a type, but not between types with different positions.
- **Handled events:** a replay includes events handled before. The client remembers those later than the
  position of their type, and skips them. While it waits for the response to a subscribe request, positions
  do not move on, so that it still remembers the events that the replay is about to include. It recognises
  them by a hash of the method and the whole of `params`. After a change of the user's access to fields, a
  replayed event does not match and is handled again. That is deliberate: matching on the timestamp and
  record ID instead could drop one of two changes to a record in the same millisecond. An event is
  remembered after `notification()` returns, so it is replayed if the client stops while handling it.
  `notification()` can therefore receive the same event more than once. An event without a valid timestamp
  is always handled, and never replayed because of it.
- **Stored positions:** `.replay_timestamp` in the working directory has a line with the replay position and
  name of each event type, then one with the timestamp, hash and event type of each remembered event. It is
  read only when the client starts. A file with only a timestamp, as earlier versions wrote, is valid and
  applies to every event type. An event type without a valid stored position starts from `FROM`, or else
  from the time the client started, which is stored once the first subscription succeeds. A file that exists
  but cannot be read is not written then, only once an event is handled. An event that does not move a
  position adds its line to the end, as writing the whole file for each of many events would hold up
  heartbeats. Otherwise new content is written over the last without emptying the file first, so that a
  failed write does not lose the last positions. The file is not replaced by a rename, as it can be a
  symbolic link or mounted on its own into a container.

## Conventions

- Keep the `ENTER YOUR INTEGRATION CODE HERE` comments in `notification()`. The README tells
  customers to look for them.
- `notification()` runs on the goroutine that reads the socket. Slow work in it blocks heartbeat
  replies, and a panic in it ends the process, again on every start, as the event is replayed. The
  client reconnects only after it returns, so network calls in it need a timeout.
- `gorilla/websocket` allows only one concurrent writer. After `subscribe()`, only `listen()` writes
  to the connection; writing from another goroutine needs a lock.
- The client verifies the server's certificate. The `InsecureSkipVerify` line in `connect()` and the
  `crypto/tls` import it needs are an opt-in for customers: keep both commented out.
- `go.mod` declares Go 1.16. Do not use newer language features without raising it.
- Avoid adding dependencies.
- `.replay_timestamp` and the built binary are git-ignored. Do not commit them. Deleting
  `.replay_timestamp` changes where replay starts.
- When changing configuration or setup steps, update `README.md` too.
