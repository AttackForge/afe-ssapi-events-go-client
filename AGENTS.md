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
shell. The event test relies on `notification()` printing the event.

The heartbeat timeout is tested with a shorter `heartbeatTimeout`, which the child process sets from
`SSAPI_EVENTS_TEST_HEARTBEAT_TIMEOUT`. The 5 second subscription timeout is not tested.

## Configuration

All configuration is through environment variables:

| Variable | Required | Purpose |
| --- | --- | --- |
| `HOSTNAME` | yes | Tenant host, without a scheme. Some environments, such as containers, already set this to the machine name. |
| `EVENTS` | yes | Comma-separated event types to subscribe to |
| `X_SSAPI_KEY` | yes | API key, sent as the `X-SSAPI-KEY` header |
| `PORT` | no | Defaults to 443 |
| `FROM` | no | ISO 8601 timestamp to replay events from. Used only when `.replay_timestamp` cannot be opened, so delete that file first if the client has already subscribed without `FROM`. |

## How it works

The whole client is in `main.go` (`gorilla/websocket` for the connection, `google/uuid` for request
IDs). It speaks JSON-RPC 2.0 over a WebSocket to `/api/ss/events`:

- **Control flow:** `main()` loops on the `action` channel. Other code sends `RECONNECT` or `EXIT` to
  it rather than reconnecting or exiting itself. `EXIT` always ends the process with code 0, even
  after an error.
- **Subscribe:** once connected, the client sends a `subscribe` request with `events` and `from`. It
  exits if the request fails or gets no response within 5 seconds. If the connection drops first, it
  reconnects instead.
- **Events:** messages with a `method` and no `id` are events, and go to `notification(method, params)`.
- **Heartbeat:** the server sends `heartbeat` requests, which the client must answer. After 31
  seconds without one, the client closes the connection. That ends the read in `listen()`, which
  sends the only `RECONNECT`.
- **Reconnect:** a failed dial or a dropped connection triggers a new connection after 1 second.
- **Replay:** each event's `params.timestamp` is written to `.replay_timestamp` in the working
  directory, and is sent as `from` on the next subscribe. Only a 24-character timestamp
  (`2024-01-01T00:00:00.000Z`) is accepted when it is read back; otherwise replay starts from now. It
  is stored after `notification()` returns, so an event is replayed if the client stops while
  handling it. `notification()` can therefore receive the same event more than once. When there is no
  stored timestamp and no `FROM`, the time of the first subscription is stored once it succeeds. A
  new timestamp is written over the last one without emptying the file first, so that a failed write
  does not lose the last one. The file is not replaced by a rename, as it can be a symbolic link or
  mounted on its own into a container.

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
