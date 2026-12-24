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
run that code too: do not run them where it would act on a live system. The client gets only the
environment variables the tests set, not those of the shell. The event test relies on
`notification()` printing the event.

In the child process, `handle()` in `main_test.go` takes the place of `handler` and calls
`notification()`. Files in the directory of the client, named after the ID of an event, make that event
fail, panic or block. The timeouts and intervals that are variables in `main.go` can be shortened with
the `SSAPI_EVENTS_TEST_...` variables at the top of `main_test.go`. The tests run in parallel, and check
how long the client waits, so a very busy machine can fail them.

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

- **Control flow:** `main()` checks the settings, loads the stored positions and then calls `connect()` in
  a loop. Each call returns when its connection has ended and its events are handled, with the time to
  connect again. The goroutine of `Connection.run()` owns the connection. `listen()` reads from it on
  another goroutine, and each event is handled on one of its own, so slow integration code does not hold
  up heartbeats unless the queue is full. Timers only close the connection, which ends the read and then
  `run()`. The client exits with code 1 after an error, and with 0 when it is interrupted.
- **Subscribe:** once connected, the client sends a `subscribe` request with `events` and `from` for each
  different replay position, with the event types that have it. A request refused with `-32603`, `-32000`
  or `-32001` is sent again on the same connection, after 1 second and then twice as long after each
  further refusal, up to 1 minute. Without an answer in 30 seconds, the client drops the connection and
  reconnects, with the same waits. Any other error means that the request itself is wrong, so the client
  exits, once it has handled the events it received. It handles no event before every request is answered or the connection has ended.
- **Order of the requests:** the server sends the replay of the first request by itself, then those of the
  others merged in the order of their timestamps, so events keep their order within a type but not always
  between types with different positions. The type of an event that failed twice gets a request of its own
  at the end until the event succeeds, because it can depend on one of another type. After each further
  failure, another of the other requests goes first. One failure can be temporary, and does not change the
  order.
- **Events:** messages with a `method` and no `id` are events, and go to `notification(method, params)`, one
  at a time and in order. When it returns an error or panics, the client drops the connection, handles
  none of the events queued after that one, and reconnects, so that they are all replayed. Queued events
  without a valid timestamp are not replayed, so it handles those before it reconnects.
- **Heartbeat:** the server sends `heartbeat` requests, which the client must answer. After 31 seconds in
  which nothing arrives, the client closes the connection. A part of a message counts too, because a
  heartbeat waits behind the events that the server sent before it, and a large one can take longer than that
  on a slow link. The server closes a connection that has not replied by the time its next heartbeat is due.
  The client cannot see that a heartbeat is waiting, so 10 seconds after each reply it sends another one that
  no heartbeat asked for, with a null `id`. The server takes a reply with any `id`.
- **Queue:** at most 1000 events wait in memory to be handled. The client then stops reading, heartbeats
  included, until one is handled. If it then reads nothing for 31 seconds, the client reconnects once the
  waiting events are handled, and the rest are replayed. The time to answer a subscribe request starts again
  once the client reads on. When that many events that were not handled before
  arrive before every subscribe request is answered, it closes the connection at once, because it could not
  read the answer. That does not count as a failed connection.
- **Reconnect:** the client connects again 1 second after a connection ends. An attempt to connect can take
  30 seconds. The wait doubles, up to 1 minute, with each connection in a row that fails or ends before
  every subscribe request is answered, and with each further failure of the same event. After a `401` it is
  5 minutes: the server refused the key, but can accept it again, for example once its owner is active again.
  Older servers also send `401` when they could not read the key. After a `403` or close code
  `1008` the client exits, once it has handled the events it received. The client also reconnects every
  hour, because the server stops sending an event type when access to it is lost, and does not start again
  by itself. Subscribing again on the open connection would not end a replay under way.
- **Replay:** each event type has a replay position of its own, which is sent as `from` on the next
  subscribe. With one for all, the other types would move it on while the server is not sending a type, and
  what was missed of that type would be lost. The server replays only events later than `from`, and can
  publish an event after another with a later timestamp. So once an event is handled, the position becomes
  ten minutes before its `params.timestamp`, or before the present time if that is earlier, unless that
  would move it back. An event that is not later than the position moves it to 1 ms before that event until
  it is handled. When it is the first of its type, the position moves to ten minutes before it and stays
  there, but goes no further back than `FROM`, or than 1 ms before the event when that is earlier.
- **Handled events:** a replay includes events handled before. The client skips those it remembers, which
  are the last 1000 of each type and any later than the position. It recognises them by a hash of the method
  and the whole of `params`. After a change of the user's access to fields, a replayed event does not match
  and is handled again. That is deliberate: matching on the timestamp and record ID instead could drop one
  of two changes to a record in the same millisecond. An event without a valid timestamp is always handled,
  and is not replayed when it fails.
- **Stored positions:** `.replay_timestamp` in the working directory has a line with the replay position and
  name of each event type, then one with the timestamp, hash and event type of each remembered event later
  than its position. When an event starts, the stored position is also before the events of the type that
  wait, so that they are replayed if the client stops. An event that arrives during another is included only
  when the next one starts, so if it was published very late and the client is killed before then, it is lost.
  The file is read only when the client starts. One with only a timestamp, as earlier versions wrote, is valid
  and applies to every event type. A position later than the present time is limited to it, unless the file
  has a remembered event of the type: the clock of the client is then behind. An event type without a valid
  stored position starts from `FROM`, or else from ten minutes before the client started, which is stored once
  the first subscription is answered. A file that exists but cannot be read is not written then, only once an
  event arrives. New content is written over the last without emptying the file first, so that a failed write
  does not lose the last positions. The file is not replaced by a rename, as it can be a symbolic link or
  mounted on its own into a container.

## Conventions

- Keep the `ENTER YOUR INTEGRATION CODE HERE` comments in `notification()`. The README tells
  customers to look for them.
- `notification()` can block for any time, but no other event is handled and the client does not reconnect
  until it returns, so network calls in it need a timeout.
- `gorilla/websocket` allows only one concurrent writer. Only the goroutine of `Connection.run()` writes to
  the connection; writing from another goroutine needs a lock.
- The replay state (`replays`, `replaysStored`, `failures`, `waiting`) has no lock. The goroutine that handles
  an event owns it while it runs, and `run()` must not use it during that time.
- The client verifies the server's certificate. The `InsecureSkipVerify` line in `connect()` and the
  `crypto/tls` import it needs are an opt-in for customers: keep both commented out.
- `go.mod` declares Go 1.16. Do not use newer language features without raising it.
- Avoid adding dependencies.
- `.replay_timestamp` and the built binary are git-ignored. Do not commit them. Deleting
  `.replay_timestamp` changes where replay starts.
- When changing configuration or setup steps, update `README.md` too.
