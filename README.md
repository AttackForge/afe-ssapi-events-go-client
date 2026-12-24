# AttackForge Enterprise Self-Service Events API
## Go Client v1.0.0

  * [Git](https://github.com/AttackForge/afe-ssapi-events-go-client.git)
  * [Support](https://support.attackforge.com/app/automations-and-integrations/self-service-events-api)

## Overview

This is a reference Go client for the Self-Service Events API. It connects to your AttackForge
Enterprise tenant over a secure WebSocket, subscribes to the events you choose, and passes each one to a
function where you add your own integration code. It reconnects when the connection drops, and receives
the events it missed.

You can use the Self-Service Events API to:

  * Receive real-time notifications on vulnerabilities for your projects,
  and export them into your vulnerability management and/or ticketing systems.
  * Receive real-time notifications on vulnerabilities for your projects,
  and update your existing dashboard applications with live notifications.
  * Receive real-time notifications on new projects and changes to existing projects.
  * Receive real-time notifications when testing starts & stops daily on your projects.
  * Receive real-time notifications when vulnerabilities are ready for retesting,
  closed or re-opened.
  * Receive real-time notifications on audit logs and user activities.

## Prerequisites

In order to receive events, you must first get access to events by your administrators.

Authentication to the Self-Service Events API is controlled using an API key.

If you do not already have an existing API key, you can generate one within the AttackForge application.

You can also check which events you have access to within the AttackForge application.

In order to access the Self-Service Events API, you must meet the following conditions:

  * You must have a valid Self-Service API key;
  * You must be provided with access to Events by the Administrators;
  * You must have Go 1.16 or later installed;
  * You must have network access to your AttackForge Enterprise tenant;
  * The machine running the client must trust the TLS certificate of your AttackForge Enterprise tenant.

Your key is static and does not expire, but it is refused while the account of its owner has expired or is
inactive. You can request a new key at any time within the application.

The client always connects over TLS (`wss://`), and sends your API key when it connects.

## Accessing the Events API

Access to the Events API, including scope of data available, is restricted to the users' data within 
the application. This means that an Administrators' API key cannot access all events or data in the system.

By default, every user in the system does not have access to any of the Events. 
Access to the Events API must be provided explicitly by an Administrator, and is controlled on an 
individual event basis.

A user can see their access to the Events API by viewing the My Events section within the SSAPI module 
in the application. An Administrator can provide access to the Events API for a user by accessing 
the Users module.

## Setting up your client

### Step 1: Download the Go client
You can download or clone the Go client from AttackForge public Git repository:

#### Website
* [Web](https://github.com/AttackForge/afe-ssapi-events-go-client.git)

#### Clone
	git clone https://github.com/AttackForge/afe-ssapi-events-go-client.git

#### Direct download
* [Zip](https://github.com/AttackForge/afe-ssapi-events-go-client/archive/refs/heads/main.zip)

### Step 2: Build client
Using a terminal, navigate to the directory where you downloaded the client in Step 1.

	$ cd ~/Documents/afe-ssapi-events-go-client

Using Go, install dependencies and build the client.

	$ go build

### Step 3: Run client
Run the following command, substituting the variables below with your configuration details:

	$ HOSTNAME="YOUR-AFE-HOSTNAME" EVENTS="YOUR-EVENTS" X_SSAPI_KEY="YOUR-API-KEY" ./afe-ssapi-events-go-client

An example is included below for reference:

	$ HOSTNAME="demo.attackforge.com" EVENTS="vulnerability-created,vulnerability-updated" X_SSAPI_KEY="YOUR-API-KEY" ./afe-ssapi-events-go-client

If your client is successfully subscribed to the events, you should see similar output in your terminal:

	Subscribed to the following events: [vulnerability-created vulnerability-updated]

After a restart there can be several of these lines, because event types with different replay positions
are subscribed to separately. The client also reconnects every hour, so that events resume after your
access to them was removed and then restored.

Your client is now working and you will see new events output to the terminal as they are 
pushed from AttackForge.

## Configuration

The client is configured with environment variables:

| Variable | Required | Purpose |
| --- | --- | --- |
| `HOSTNAME` | Yes | Hostname of your tenant, without `https://`. Some environments, such as containers, already set this to the machine name, so make sure to override it. |
| `EVENTS` | Yes | Comma-separated list of the event types to subscribe to |
| `X_SSAPI_KEY` | Yes | Your Self-Service API key |
| `PORT` | No | Port to connect to. Defaults to 443. |
| `FROM` | No | ISO 8601 timestamp, with a time zone, to receive past events from, e.g. `2026-01-31T00:00:00.000Z`. Used only for event types with no stored replay position. See [Missed events](#missed-events). |

Keep your API key out of source control.

## Adding your integration code

You can now work on your integration code to start actioning these events.
Open main.go with a text editor - the file is located in your client directory.
Your code will replace the following section within this file:

	/* ENTER YOUR INTEGRATION CODE HERE */
	/* method contains the event type e.g. vulnerability-created */
	/* params contains the event body e.g. JSON object with timestamp & vulnerability details */
	/* set a timeout on network calls: no other event is handled, and the client cannot reconnect, until this returns */
	/* return an error when the event could not be handled: the client then reconnects and receives it again */

After each change, build the client again as in [Step 2](#step-2-build-client), then restart it.

If you have integration code from an earlier version of this client, note that `notification()` now returns
an `error`. End it with `return nil`.

### How events are handled

  * Events are handled one at a time, in the order they arrive. An event counts as handled when
  `notification()` returns `nil`. Work that your code leaves to another goroutine is not waited for.
  * If it returns an error or panics, the client reconnects and receives that event again. Later events wait
  until it succeeds. The client waits 1 second before it reconnects, and twice as long after each further
  failure of that event, up to 1 minute. To skip an event that cannot be handled, return `nil`.
  * After a reconnect or restart, the missed events of one type can arrive before those of another, so an
  update can arrive before the event that created the record. Return an error for such an update: from its
  second failure on, the client asks for the events of another type first each time it reconnects, until the
  update succeeds. With several event types, that can take a few more failures.
  * The same event can arrive more than once, for example when the client stops while handling it, or
  when your access to some of its fields changes before it is replayed. Make sure that your code
  can handle an event twice.
  * The client does not limit how long `notification()` can take. Set a timeout on any request your code
  makes, so that one without a response returns an error instead of blocking the client.

### Running the tests

The tests run the client against a local mock server, so they do not need a tenant or an API key. Most of
them fail on macOS and Windows, where Go does not accept the certificate of the mock server. To run them:

	$ go test

The tests send made-up events to your `notification()` code. Do not run them where that code would act on a
live system.

## Missed events

The client keeps a replay position for each event type in a file named `.replay_timestamp`, in the
directory you run it from. The position is ten minutes before the latest event handled, because events do
not always arrive in the order of their timestamps. When the client reconnects or restarts, it receives the
events of each type later than its position, and skips those it remembers handling.

  * An event type without a stored position starts from `FROM`, or from ten minutes before the client
  starts when `FROM` is not set. That includes an event type that you add to `EVENTS` later.
  * Once a position is stored for an event type, `FROM` is ignored for it. To use `FROM` again, stop the
  client and delete the file. Keep `FROM` set until the first event arrives: with `FROM` set, the file is not
  created before then.
  * AttackForge keeps events for three weeks. Older ones are not received, whatever the value of `FROM` or the
  stored position.
  * Keep the file when you move or redeploy the client. In a container, store it on a volume. If it is lost,
  events sent while the client was stopped are missed unless you set `FROM`.
  * Run each copy of the client from its own directory, so that they do not share the file.

## Troubleshooting

  * **The client exits with "Environment variable ...":** set or correct the variable it names.
  * **The client keeps failing to connect:** it tries again after 1 second, and waits twice as long after each
  further failure, up to 1 minute. Check `HOSTNAME`, `PORT` and your network access to the tenant. If the error
  is about a certificate, the machine does not trust the certificate of your tenant.
  * **"Subscription request ... failed" and "Trying again":** the server refused the subscription because of a
  temporary error, or because you have no access to any event (code `-32001`). The client keeps trying, and
  receives events once your access is given or restored, without a restart.
  * **"Subscription request ... timed out":** the server did not answer within 30 seconds. The client
  reconnects and tries again.
  * **"The request is wrong":** the server refused the subscription for a reason that trying again does not
  change. Check the error printed before it, and the values of `EVENTS` and `FROM`.
  * **"Trying again does not help":** the server refused the connection with status 403, or closed it because
  your API key or the AttackForge licence is no longer valid. Fix the cause, then start the client again.
  * **"Check X_SSAPI_KEY":** the server refused the connection with status 401, because the API key is missing
  or wrong, or the account of its owner has expired or is inactive. The client tries again every 5 minutes, so
  it recovers once the key is accepted. Older versions of AttackForge also answer 401 when they could not read
  the key, which passes by itself.
  * **"Waiting for notification() to finish before reconnecting":** the connection ended while your code was
  still handling an event. The client reconnects when your code finishes.
  * **"Too many events before the subscription was answered":** a large replay arrived before the answer to the
  subscription. The client handles the events it has, then reconnects and receives the rest.

After an error that it cannot recover from, the client exits with code 1. It does not restart itself.

## License

[MIT](LICENSE)
