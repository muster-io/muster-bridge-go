# muster-bridge-go

The Go library for writing a bridge between [Muster](https://github.com/muster-io/muster) and a messenger it does not
support natively: the library serves Muster's bridge protocol (`api/bridge.yaml`) — tokens, validation, idempotency,
events and signed push — and the bridge author writes only the calls to their messenger. MIT licensed.

A bridge is a small HTTP service that Muster calls to post, edit and reply to messages, and that reports what people do
in the messenger — button presses, messages in Threads, Account link tokens — as events. Why the protocol exists and
how it is versioned is Muster's
[ADR-0017](https://github.com/muster-io/muster/blob/master/design/adr/0017-bridge-protocol-for-messengers-without-native-support.md);
the protocol itself is [`api/bridge.yaml`](https://github.com/muster-io/muster/blob/master/api/bridge.yaml), of which
this repository keeps a byte-for-byte copy.

## Install

```sh
go get github.com/muster-io/muster-bridge-go@latest
```

Go 1.26 or newer. The package is `bridge`. Versions stay `0.x` until Muster 1.0. Every `0.x` release speaks
protocol version 1; a breaking protocol change would be a new protocol version, not a new library version.

## Quick start

[`examples/minimal/main.go`](examples/minimal/main.go) is a whole bridge in one file. Its messenger lives in memory.
The log shows channel messages and Account link codes. For Page sends and edits it shows only the message id,
the presence of a layout, the status and the number of buttons. The example keeps each person's latest answer
to a Page press in memory and leaves the text out of the log. Run it with the token a Bridge Connection in
Muster would hold.

```sh
printf example-token > /tmp/bt
go run ./examples/minimal -token-file /tmp/bt
```

It listens on `127.0.0.1:18095` (`-listen`), knows the channels `alerts` and `ops` (`-channels`) and the people
`alice` and `bob` (`-users`), and offers every feature of the protocol, or only those that `BRIDGE_FEATURES` lists:
`buttons`, `thread_messages`, `direct_messages` (including Pages and `user_lookup` by login), `private_answers`,
`native_mentions`, `quiet_messages`, `status_color`, `deletion_events`, `delete`, `structured_blocks` and
`edit_thread_replies`. With `-push-url` and
`-push-secret-file` it pushes its events as well. In another terminal:

```sh
curl -s -o /dev/null -w '%{http_code}\n' 127.0.0.1:18095/v1/info          # 401: no token
curl -s -H 'Authorization: Bearer example-token' 127.0.0.1:18095/v1/info \
  | jq -c '{protocol_version, user_lookup}'                                 # {"protocol_version":"1","user_lookup":"login"}
```

Then let Muster's conformance check run every step of the protocol against it, from Muster's development image. The
check reaches the example on the host's loopback, which `--network host` gives only on Linux:

```sh
docker run --rm --network host -v /tmp/bt:/token:ro ghcr.io/muster-io/muster:edge bridge check \
  http://127.0.0.1:18095 --token-file /token --channel alerts --forbidden-channel nobot --handle alice \
  --no-interactive
```

```text
PASS info
ROLES messenger
PASS channel_check
PASS post
PASS replayed_key
PASS buttons
PASS edit
PASS thread_reply
PASS thread_ref
PASS forbidden_channel
PASS user_lookup
PASS direct_message
PASS direct_message_page
PASS structured_blocks
PASS edit_thread_reply
PASS delete
PASS poll
SKIP press: --no-interactive
SKIP push: --no-interactive
PASS answer
SKIP notification: the bridge is not in the role gateway
SKIP notification_acknowledged: the bridge is not in the role gateway
```

The heart of the example is a `bridge.Config`, a messenger and the handler:

```go
cfg := bridge.Config{
	Name:          "muster-bridge-go minimal example",
	Version:       "0.0.0",
	MessengerName: "Minimal example",
	Bots:          []bridge.Bot{{Name: "main", Token: token}},
	Limits:        bridge.Limits{MaxBodyLength: 4000},
	Capabilities: bridge.Capabilities{
		Buttons: &bridge.Capabilities_Buttons{MaxPerMessage: 5, MaxPerRow: 5, DataMaxBytes: 64,
			Styles: []bridge.ButtonStyle{bridge.ButtonStylePrimary, bridge.ButtonStyleSuccess,
				bridge.ButtonStyleNeutral, bridge.ButtonStyleDanger}},
		ThreadMessages: new(bridge.CapabilitiesThreadMessagesAll),
		StructuredBlocks: new(true),
		EditThreadReplies: new(true),
		DirectMessages: &bridge.Capabilities_DirectMessages{BotCanStart: true, Pages: new(true)},
		Delete:         &bridge.Capabilities_Delete{},
	},
	UserLookup: bridge.InfoUserLookupLogin,
}
b, err := bridge.New(cfg, c) // c implements Messenger and each advertised optional interface

mux := http.NewServeMux()
mux.Handle("/v1/", b.Handler())
// Outside the protocol: press the first button of a message as a person, for scripts.
mux.HandleFunc("POST /demo/press", func(w http.ResponseWriter, r *http.Request) { c.demoPress(w, r, b) })
```

`POST /demo/press` `{"message_id": "wl7ffy-m2", "user": "alice"}` presses the first button of message `wl7ffy-m2` as
`alice`, so that a script can play the person of an interactive check. It has no authentication of its own: keep it
on loopback. Message ids start with a prefix that is random for each start of the example, so that a restarted example
never reuses an id that Muster still holds.

## Writing a bridge

1. Implement [`bridge.Messenger`](https://pkg.go.dev/github.com/muster-io/muster-bridge-go#Messenger): `PostMessage`,
   `EditMessage`, `ReplyInThread`, `CheckChannel` and `AnswerEvent`, each given the name of the bot whose token Muster
   sent. For the features you declare, also `UserFinder` (a `UserLookup` other than `none`), `DirectMessenger`
   (`Capabilities.DirectMessages`), `DirectMessageEditor` (`Capabilities.DirectMessages.Pages`), `Deleter`
   (`Capabilities.Delete`) and `ThreadReplyEditor` (`Capabilities.EditThreadReplies`). `bridge.New` refuses a configuration whose
   features lack their interface, or whose `info` would not match the protocol, and names the reason.
2. Answer the messenger's failures with `bridge.TransientError`, `RateLimitedError` (with the wait and the scope),
   `GoneError` (with `bridge.ReasonEditWindowClosed` for an edit the messenger refuses only for the message's age),
   `ForbiddenError` or `InvalidError`. Any other error, and a panic, is answered as `transient` with a generic detail
   and logged without the token.
3. Mount `b.Handler()` at the bridge's base URL, under a path prefix with `http.StripPrefix`. Serve it with no
   `WriteTimeout`, or one above 75 seconds: `pollEvents` holds a request for up to 60 seconds, and a shorter
   `WriteTimeout` cuts such a poll off without an answer, so that its events reach Muster late.
4. Report what the messenger tells you: `b.Press`, `b.ThreadMessage`, `b.MessageDeleted` and `b.DirectMessage`. Each
   returns at once, so you confirm a press to your messenger within its deadline whatever Muster does; give the
   messenger's own update id, so that an update it delivers twice is queued once. A direct message that is an Account
   link token becomes an `account_link` event. Other text sent to the bot privately is ignored.
5. Render each message once. A Root message, test message or Thread reply always has a complete CommonMark
   `body`. On create and edit the library checks the required envelope independently and drops the entire optional
   `layout` on any invalid block. Use `body` when `Layout` is nil. With Compact, follow `Layout.Order` for the movable
   fields, text, labels and alerts. An earlier sender can omit the order. See [Example_layout](example_test.go)
   and [structured messages](#structured-messages-and-thread-replies).
6. Turn Mention markers into native mentions or plain names with `bridge.ReplaceMentions`. Each entry of `mentions`
   has a `Kind`: `user` (also an entry without `kind`), `group` (the group's name in `ExternalId` and `DisplayName`) or
   `everyone` (the symbolic name `channel`, `here`, `all` or `everyone`). To receive groups and everyone, set
   `Config.GroupMentions` and `Config.EveryoneMentions` (a list of those four names, each once; `bridge.New` refuses any
   other); Muster sends only what `info` declares, and a Team mention or group entry of a Destination needs
   `GroupMentions`. `b.ReplaceMentions` shows an entry of a kind the bridge did not declare as the marker's link text,
   and the library never refuses an entry for its kind, since Muster's copy of `info` may be older. `Example_groupMentions`
   in [`example_test.go`](example_test.go) renders a user, a group and `here`.
7. For pushes, give a bot a `PushTarget` — the callback URL and the push secret that its Bridge Connection in Muster
   shows — in `Config.Bots` or later with `b.SetPush`; `b.Close` stops the pushers.
8. `bridge.NewMemoryStore`, the default `Store`, forgets Idempotency-Keys and queued events on a restart, and holds a
   day of events and answers in memory; implement `Store` over your database to keep them. Long polls and pushes are
   woken in the process that queued an event, so with several processes over one store, run each bot in one process
   only.

The package documentation, on [pkg.go.dev](https://pkg.go.dev/github.com/muster-io/muster-bridge-go) and in
[`doc.go`](doc.go), describes what the library does for every operation; [`example_test.go`](example_test.go) has
runnable examples.

## Structured messages and Thread replies

Set `Capabilities.StructuredBlocks` to `new(true)` for ordered `Layout.Blocks` on Root messages and tests
and `ThreadLayout.Blocks` on replies. Older senders can omit the layout. Compact fields and blocks can
arrive together. Choose one representation. A blocks-only layout has no Compact heading.

Use `bridge.RenderBlocks` as in [ExampleRenderBlocks](example_test.go). Return `false` for an unfamiliar kind or
format to put its CommonMark fallback in the original position. Each occurrence has its own ID, including repeated
Labels blocks. The other fields contain plain text. Escape them for your messenger and use the resolved emoji
of each resolved row. Show the supplied Root title and emoji once. The visibility flags describe the composed
title. Appending a number or status word could reveal a value the author hid.

Enable edits separately with `Capabilities.EditThreadReplies: new(true)` and implement `ThreadReplyEditor`.
A missing or false flag leaves the route disabled even if the method exists. Deletion has its own capability.
For `PATCH /v1/thread-replies/{reply_id}`, check the original bot, channel, parent `MessageId` and `ThreadRef`
against the exact reply ID your `ReplyInThread` returned. Edit quietly without Mentions. An empty button list
clears the buttons. Repeated edits succeed. Return `bridge.ForbiddenError` for an inaccessible channel
and `bridge.InvalidError` for an address that does not match the reply.
Return `bridge.GoneError` for a lost reply or Thread and include
`bridge.ReasonEditWindowClosed` for an expired edit window. Never post a replacement. A bare HTTP 404
does not establish that a message is gone.

The entire escaped JSON request on each of the four operations can occupy up to 4 MiB inclusive.
The body has a separate limit of `Limits.MaxBodyLength` Unicode code points and the plain Root title
can have up to 512 code points.

## Pages by direct message

For Account link codes alone, keep implementing `DirectMessenger`. A code has no layout and needs only a
`MessageId` in the answer. Set `Capabilities.DirectMessages.Pages` to `new(true)` to declare
`direct_messages.pages`. This promises to send and edit Pages and to report presses if you offer buttons.
`bridge.New` then requires both `DirectMessenger` and `DirectMessageEditor`.

* **Send** a Page when `SendDirectMessage` receives a non-nil `Layout`. Render the CommonMark `Body` or use the
  plain text of the layout as in `Example_directMessagePage` in [`example_test.go`](example_test.go). Show the
  supplied `Buttons` in order and keep each button's data. Return both `MessageId` and a non-empty `ChatId`.
  The library returns those ids on replay. For a known refusal of a Page, use
  `bridge.ForbiddenError(detail, bridge.ReasonBotBlocked)` or `bridge.ReasonAccountUnavailable` as appropriate.
  For other refusals use `bridge.ForbiddenError(detail)`.
* **Report a press** with `b.Press`. Set `Press.DirectChatId` to the returned chat id, `MessageID` to the message
  id, `User` to the person who pressed and `Data` to the button's original data. The event carries
  `direct_chat_id` in both polling and push. `Press.Chat` stays local. In `AnswerEvent`, keep the answer private.
  If an ephemeral answer or pop-up is unavailable, reply in the direct chat with the person who pressed and
  return `bridge.AnswerShownShownAsDirect`. Only channel presses fall back to the Thread.
* **Edit** the Page in `in.ChatId` by the message id given to `EditDirectMessage`. Replace its text and layout,
  remove all buttons and avoid notifying the person again where the messenger permits. Repeating an edit should
  succeed. Return `bridge.GoneError` if the person deleted the Page. Report `MessageDeleted` only for channel
  messages, even when the messenger uses the same ids in direct chats.

## Writing a gateway

A bridge can instead, or also, be a Notification gateway: it reaches a person outside a messenger, by phone call or SMS
for example. Set `Config.Roles` to `[]bridge.Role{bridge.RoleGateway}`, pass an implementation of
[`bridge.Gateway`](https://pkg.go.dev/github.com/muster-io/muster-bridge-go#Gateway) as `Config.Gateway`, and pass a nil
Messenger to `bridge.New`; with both roles, give both. `bridge.New` refuses a role without its implementation, and an
implementation without its role.

1. `SendNotification` is given the contact, the text, the language and, when the person can acknowledge, an `Action`
   with its `Label` and `Data`. Return the id of the notification; a contact the provider refuses for good is an
   `InvalidError`, credentials it refuses a `ForbiddenError`. The library keeps the idempotency of the call (a repeated
   `Idempotency-Key` answers the first id with `replayed` true and calls nothing) and refuses a text over 1,000 code
   points and action data over 64 bytes before your code runs.
2. When the person acknowledges, call `b.Acknowledge(ctx, bot, notificationID)`. It queues `notification_acknowledged`
   with the notification's action data, for polling and push; a notification without an action, or one the bridge
   did not send, is refused with `ErrNoAction` or `ErrUnknownNotification`. The library keeps the data for 24 hours in
   the `Store`.
3. `Answer` is given the event and the text that Muster answers it with. During a phone call, Muster answers a pushed
   event before it answers the push, so the text can be said to the person still on the line: use the push mode for
   such a bridge and say it inside `Answer`.

[`examples/gateway`](examples/gateway/main.go) is a whole gateway in one file, with a provider in memory that logs each
notification. Its page `/demo/acknowledge` lists the notifications with a button each, and `POST /demo/acknowledge`
`{"notification_id": "…"}` acknowledges one from a script. `Example_gateway` in [`example_test.go`](example_test.go) is
the same in a few lines. Check it with a contact:

```sh
go run ./examples/gateway -token-file /tmp/bt &
docker run --rm --network host -v /tmp/bt:/token:ro ghcr.io/muster-io/muster:edge bridge check \
  http://127.0.0.1:18095 --token-file /token --contact +10000000001 --no-interactive
```

Without `--no-interactive` the check prints `WAIT notification_acknowledged: …, notification_id <id>` and waits for the
acknowledgement, which you give from the example's page; `make conformance` plays that person.

## Checking a bridge

`muster bridge check <url> --token-file <file> --channel <id>` runs every step of the protocol against a bridge and
prints `PASS`, `FAIL` or `SKIP` for each; `--forbidden-channel` and `--handle` enable the steps that need them. Without
`--no-interactive` it also waits for a person to press a button (`press`) and, for a bridge that pushes, receives the
push (`push`): it prints `PUSH <url>` once its listener (`--push-listen`) is up — point the bridge's push target there,
with the secret of `--push-secret-file` — and `WAIT press: …, message_id <id>` before it waits. `make conformance`
plays that person through the minimal example's `POST /demo/press` and the chat example's `POST /chat/api/press`; do
the same in your bridge's tests with your messenger's own means.

## The example bridge

[`examples/chat`](examples/chat) is a bridge with a messenger of its own: a small chat in memory with a web page —
channels, Threads, buttons in their style hints, direct chats between a person and the bot, a picker of who you are,
and an event log — served beside the Bridge protocol on one port. Its direct messages support Account link codes
only, so `muster bridge check` skips `direct_message_page` here. To try Pages, use the minimal example with
`--handle alice` on the check. The chat image is published for linux/amd64 and linux/arm64, as
`vX.Y.Z` for each release and as `edge` and `sha-<7 hex digits>` for each commit on `master`:

```sh
docker run --rm -p 8095:8095 -e BRIDGE_TOKEN=example-token ghcr.io/muster-io/muster-example-bridge:<version>
```

The page is then at `http://127.0.0.1:8095/`. In Muster, create a Bridge Connection with the base URL at which Muster
reaches the example, such as `http://127.0.0.1:8095`, and the same token, and a Destination on it for the channel
`alerts`. With the event delivery Polling, Muster polls the example for its events. For Push, start the example with
`BRIDGE_PUSH_URL` set to the callback address that the Bridge Connection shows, and `BRIDGE_PUSH_SECRET` (or
`-push-secret-file`) set to its push secret. `BRIDGE_FEATURES` limits the features it offers, comma-separated: with
`BRIDGE_FEATURES=thread_messages`, for one, it shows no buttons and people answer with Text commands in Threads.

The page and its JSON API under `/chat/api/` have **no authentication** of their own: whoever reaches them reads every
message and acts as any person. Put them behind some, such as an authenticating proxy, before the example is reachable
from beyond your machine. [`examples/chat/README.md`](examples/chat/README.md) shows how to run it next to
`muster dev`, link accounts, and drive the page from scripts.

## The protocol copy

[`api/bridge.yaml`](api/bridge.yaml) is a copy of Muster's, never edited here: the library embeds it to validate
requests and answers, and [`models.gen.go`](models.gen.go) is generated from it. `make spec-check` compares it with the
one on Muster's `master` byte for byte, every day in CI; `make spec-sync` takes the new one and regenerates the models.

## Development

The Makefile is the only entry point; `make help` lists the targets.

| Target | Does |
|---|---|
| `make fmt` | formats the code (gofmt and goimports through golangci-lint) |
| `make lint` | checks the licence headers, `go.mod` and `go.sum`, and the code with golangci-lint |
| `make test` | runs the tests of the package and the examples with the race detector, and the coverage gate of 90 % of the package (`models.gen.go` excluded) |
| `make test-corpus` | downloads and checks the [shared Bridge cases](testdata/profile-blocks/README.md) next to `MUSTER_SPEC_URL` and runs them against the SDK |
| `make generate`, `make generate-check` | generates `models.gen.go` from `api/bridge.yaml`; fails when it is stale |
| `make spec-check`, `make spec-sync` | compares `api/bridge.yaml` with Muster's; replaces it and regenerates |
| `make licenses` | fails on a linked dependency outside MIT, MIT-0, BSD-2-Clause, BSD-3-Clause, Apache-2.0, ISC, 0BSD, Unlicense and CC0-1.0 |
| `make vulncheck` | finds vulnerable Go code that is called (govulncheck) |
| `make build` | builds the package, `bin/minimal`, `bin/chat` and `bin/gateway` |
| `make ci` | `lint`, `generate-check`, `spec-check`, `licenses`, `test`, `test-corpus` and `build` |
| `make image` | builds the example bridge's image for this machine (`IMAGE`, `muster-example-bridge:dev` by default) and prints its `-help`; needs Docker |
| `make conformance` | runs `test-corpus`, then `muster bridge check` from `ghcr.io/muster-io/muster:edge` (`MUSTER_IMAGE`) against `minimal` with all four flag pairs and interactive push, `chat` three times and `gateway` twice. Requires Linux and Docker |
| `make clean` | removes `bin/`: the examples, the coverage profiles and the installed tools |

The pinned tools (golangci-lint, go-licenses, govulncheck, oapi-codegen) are built into `bin/tools/` on first use.

## Contributing, security and licence

[CONTRIBUTING.md](CONTRIBUTING.md) says how to contribute, [AGENTS.md](AGENTS.md) is the guide for everyone who
changes the code, and [SECURITY.md](SECURITY.md) how to report a vulnerability privately. The library is under the
[MIT licence](LICENSE); contributions are accepted under it, without a CLA.
