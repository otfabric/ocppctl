# ocppctl Releases

## v0.7.0

**Date:** 2026-12-24
**Previous release:** v0.6.6

### Summary

`server start` writes its events from bounded queues on a goroutine of their own, counts
each connection from accept to the end of its session, in all and per source address,
checks `--allow` when a connection is accepted, and stops within 10 s also when stdout
does not take its events. A new flag, `--max-stations-per-source`. Some behaviour changes,
listed under Breaking. Built on go-ocpp v0.10.0 (was v0.9.0).

### Breaking

- **Events are written from queues, and some can be dropped.** Before: each event was
  written to stdout as it happened, by the goroutine of the station or request it
  concerned, which waited for the write. Now: events go into three queues (refused
  connections, authentication refusals, station events), each bounded in events and bytes
  and shared out by source address, and one goroutine writes them, taking the queues and
  the sources in turn. A refusal past its source's share is dropped; a station event past
  its source's share waits for that source's earlier events, and past its queue is
  dropped. Dropped events are counted and reported in `dropped` events, at most once a
  second. The events of one source in one queue keep their order; events of different
  sources may come out in another order than before. Who notices: a consumer that relied
  on the order of events across stations, or on all refusals being written while stdout
  fell behind.
- **`--allow` is checked at accept.** Before: an address outside `--allow` got an HTTP 403
  answer after its TLS handshake and request. Now: its connection is closed when it is
  accepted, with no TLS handshake and no answer, and a `refused` event says
  `address not allowed (connection closed at accept)`. Who notices: a client outside
  `--allow` that expected HTTP 403 (it now sees the connection closed).
- **An `--allow` that names no address exits 3.** Before: `--allow ""`, `--allow ,`,
  `--allow " "` or `OCPPCTL_ALLOW=,` were taken as no `--allow`, and any address was
  accepted. Now: they are refused with exit 3 (`invalid_input`). There is no option to
  get the old behaviour back: leave `--allow` out to accept any address. Who notices: a
  script that passes an empty variable to `--allow`.
- **Connections are counted from accept to the end of their session.** Before:
  `--max-stations` bounded the sessions and the stations being authenticated (go-ocpp);
  connections still in their TLS handshake or sending their request headers were not
  counted, and were bounded by time only, 10 s for each of the two. Now: each connection
  counts from accept until its session has ended: at most `--max-stations` in all, and at
  most `--max-stations-per-source` from one source (an IPv4 address, an IPv6 /64, or one
  shared source for addresses that are not IP addresses), whether the station
  authenticates or not. The default share is 1 with one or two stations, and with three
  or more max(2, total/8), always below the total. A connection past either limit is
  closed at accept and reported as `too many connections (connection closed at accept)`,
  where go-ocpp answered HTTP 503 before. A connection has 10 s from accept for its TLS
  handshake and request headers together. Accepted connections get TCP keep-alive (15 s
  idle, 3 probes 5 s apart), on Linux a `TCP_USER_TIMEOUT` of the same 30 s, and each
  write to them ends within 30 s: a peer that has gone silent is detected within about
  30 s, and its connection closed. Where the system cannot set these values (OpenBSD,
  Windows before 10 version 1709), and for unacknowledged data outside Linux, detection
  takes longer: `--ping-interval` bounds it at about twice the interval. A station that
  connects again counts in the share of its new connection's source; the session it
  replaces is closed, its connection at the latest 3 s later, and its place is given back
  once its session has ended. With one or two stations, a station that reconnects from
  the same address is admitted once its previous connection is detected closed (within
  about 30 s, or sooner with a ping interval). Who notices: sites with more stations
  behind one address (a NAT, an OCPP 2.0.1 Local Controller) than the default share,
  which set `--max-stations-per-source` to their number, below `--max-stations`; and a
  station that reconnects before its old session has ended to a server at its limit.
- **Text from peers is cut in events.** Before: a refused event repeated the request path
  in full, and an identity, an action or an error description of any length was repeated
  as received. Now: a path in a reason is cut past 200 bytes, and those fields past 512
  bytes; each says `(cut, N bytes)`. Who notices: a consumer that matched on long
  identities or paths.
- **Stop within 10 s; a second Ctrl-C ends the process.** Before: `server start` stopped
  only once stdout had taken all queued events, and a second Ctrl-C was ignored. Now: stdout
  has until 9 s after the stop began; past that, the events not written are counted on
  stderr and `server start` returns. A second Ctrl-C ends the process at once. Who
  notices: a consumer that stops reading stdout and then interrupts the server.

### Added

- **`--max-stations-per-source`** (`OCPPCTL_MAX_STATIONS_PER_SOURCE`): the most
  connections from one source. 0 or unset: 1 with one or two stations, and with three or
  more max(2, total/8), always below the total. A value given must be below
  `--max-stations`, or 1 when that is 1; otherwise exit 3.
- **`dropped` event**, with `class`, `source`, `reason` and `dropped` (docs/json-output.md).

### Changed

- **Built on go-ocpp v0.10.0** (was v0.9.0). See go-ocpp's RELEASE.md, section v0.10.0.
  `server start` gives go-ocpp the same two limits, `--max-stations` and
  `--max-stations-per-source`. With `--ping-interval`, a pong is now awaited for at most
  the interval or 10 s, whichever is shorter (before: the interval). The `client` commands
  are not affected.
- Engineering policy 1.11 (`.otfabric/policy.yaml`); the shared workflows move to
  otfabric/.github v3.10.0.
- **Windows: the control socket.** docs/server-config.md and SECURITY.md say that the
  socket's mode 0600 and the warning about a shared directory are Unix only; on Windows,
  the directory's access control list decides who can open the socket.

### Tests

- `internal/csms`:
  - The output: `TestSourceOf`, `TestBudgetShareBelowTotal`, `TestSmallQueue`,
    `TestClassesHaveTheirOwnRoom`, `TestStationWaitsForItsOwnSource`,
    `TestStationWaitEnds`, `TestDropReports`, `TestCloseBoundedWhileWriteHeld`,
    `TestDispatcherWaitsForItsOwnSource`, `TestRefusedEventPathBounded`,
    `TestStationAnsweredWhileRefusalReportHeld`, `TestRefusalsWhileOutputHeld`,
    `TestRunReturnsWhileOutputHeld`, `TestRefusedEventSize`, `TestEventFieldsBounded`.
  - The connections: `TestAdmissionBudget` (TLS handshake and request headers),
    `TestAdmissionBudgetAsGoOCPP` (the same bound as go-ocpp's own `Serve`),
    `TestAllowAtAccept`, `TestAdmissionDeadlineFromAccept`, `TestSharePerSource` (IPv4,
    IPv4-mapped, IPv6 /64, no address; sessions and connections not yet authenticated),
    `TestShareWithAuthentication`, `TestShareOfReplacement`, `TestShareSmallTotals`,
    `TestMaxStationsPerSource`, `TestPlaceKeptUntilSessionEnds`,
    `TestAdmissionReleasePoint`, `TestAdmittedDeadlines`, `TestAdmissionListenerErrors`,
    `TestAdmissionHandshakeEnds`, `TestAdmissionLogOverflow`, `TestAllowNamesNoAddress`,
    `TestReplacementFromTheSameSource`, `TestConnContextOfOtherConnection`,
    `TestAcceptedKeepAlive`, `TestKeepAliveInPart`,
    `TestUserTimeoutOnAcceptedConnection` (Linux), `TestSilentPeerWithDataInFlight`,
    `TestReplacedSessionDrainBounded`, `TestReplacedSessionWaitingKeepsItsPlace`.
- `internal/types`: `TestDroppedEventText`.
- `cmd`: `TestServerAllowGivenEmpty`, `TestStopWithStalledOutput`, `TestExecute`,
  `TestSecondInterrupt` (Unix).

---

## v0.6.6

**Date:** 2026-12-06
**Previous release:** v0.6.5

### Summary

`server start` now closes the connection of every request it answers itself at once,
also when the request announced a body that never comes. No command, flag, exit code or
JSON output changes.

### Fixed

- **`server start`:** a request that the CSMS answers itself (HTTP 404 for a wrong path,
  403 for an address outside `--allow`, 503 once the server is stopping) asks for its
  connection to be closed. When the request announced a body, Go's HTTP server first read
  that body, up to 256 KiB, without a deadline, so a client that did not send it kept the
  connection open. The CSMS now stops reading such a request when it answers, and the
  connection closes. The answers and the `refused` events are unchanged. Requests handed
  to go-ocpp are bounded by go-ocpp v0.9.0 itself.

### Tests

- `internal/csms`: `TestAnsweredRequestEndsItsConnection` (404, 403 and 503, each with
  20 connections that announce a body and do not send it: none stays open) and
  `TestRefusedPasswordEndsItsConnection` (the same for a request go-ocpp refuses with
  401). Both failed before; the second passes with go-ocpp v0.9.0 alone.

---

## v0.6.5

**Date:** 2026-12-06
**Previous release:** v0.6.4

### Summary

Built on go-ocpp v0.9.0 (was v0.8.1). go-ocpp v0.9.0 fixes
[GHSA-r4pm-hfpw-8992](https://github.com/otfabric/go-ocpp/security/advisories/GHSA-r4pm-hfpw-8992)
and completes go-ocpp's work on application code: nothing in the library waits for it any
more. No command, flag, exit code or JSON output changes, and no code change in ocppctl.

### Changed

- Built on go-ocpp v0.9.0 (was v0.8.1). See go-ocpp's RELEASE.md, section v0.9.0. These
  are its Breaking changes that reach ocppctl, and what users can notice:
  - **A lost connection is noticed while a handler runs** (`client run`, and the other
    client commands, which answer the CSMS too). Before: after a lost connection, go-ocpp
    waited for the handler answering a CSMS request on that connection to return before
    it noticed the loss; until then the connection counted as up and was not redialled.
    Now: the loss is noticed and reported at once, and `client run` redials (unless
    `--no-reconnect`); the handler runs on, and its answer is lost with the old
    connection. Who notices: a simulated station whose event output is held up (a
    consumer that stops reading ocppctl's stdout) when the connection drops; it now
    reports the loss and reconnects instead of staying connected until the output moves.
  - **The state handler no longer holds the redial.** Before: once 16 state changes waited
    for ocppctl's state handler, go-ocpp's supervisor waited for it before it recorded the
    next lost connection. Now: the oldest waiting change is dropped, and the handler is told
    the latest ones. ocppctl's state handler only records the state and emits an event, so
    this is reached only when its event output is held up; then `disconnected` and
    `reconnecting` events of a flapping connection can be missing in between.
  - **The graceful close ends at the response timeout.** Before: closing a client connection
    (go-ocpp's `Shutdown`) waited for the answers and SENDs in flight for ocppctl's 5 s
    bound. Now: also at go-ocpp's response timeout, `--timeout`, when that comes first.
    Who notices: a client command run with `--timeout` below 5 s whose last answer or SEND
    takes longer than that to be written.
  - **A 2.1 SEND stream no longer closes the connection.** Before: while a CALL of
    ocppctl awaited its answer, a peer streaming SENDs past go-ocpp's incoming queue
    closed the connection with 1008. Now: the SENDs past the bound are dropped and counted
    by go-ocpp, and the connection goes on. Who notices: a `server start` control-socket
    CALL, or a client command's CALL, to a peer that streams SENDs faster than they are
    handled: the connection stays up, and the dropped SENDs are not reported
    (`send_received`) or listed.
  - **Observation classes** (`server start --debug`). Before: one goroutine wrote go-ocpp's
    log records in the order they happened. Now: the records of an authentication refusal
    are written by a goroutine of their own, and their order with the other records is not
    kept; the records of refusals made before authentication (no identity, a foreign
    Origin, the authentication budget) are counted past an eighth of go-ocpp's queue per
    source and reason, and one Warn record says how many. Who notices: someone reading
    the `--debug` output of a flood of refused requests: fewer lines, and a count.
- The other Breaking changes of go-ocpp v0.9.0 do not reach ocppctl: its authenticators
  (Basic credentials in memory, certificates) decide at once; `server start` stops with
  go-ocpp's `Shutdown`, not `Close`; its client `Metrics` (the handshake recorder) is safe
  for concurrent use; it sets no decision observer or message authorizer, reads no go-ocpp
  `Stats`, and its session handlers do not panic.

### Documentation

- docs/KNOWN_ISSUES.md: ocppctl requires go-ocpp v0.9.0.

---

## v0.6.4

**Date:** 2026-12-05
**Previous release:** v0.6.3

### Summary

Built on go-ocpp v0.8.1 (was v0.7.1). This fixes
[GHSA-wfm2-h5ch-8ph7](https://github.com/otfabric/go-ocpp/security/advisories/GHSA-wfm2-h5ch-8ph7),
which was fixed in go-ocpp v0.8.0. The simulated station now reports a follow-up message that
go-ocpp refuses to run. No command, flag or exit code changes, and the JSON output is unchanged.

### Changed

- Built on go-ocpp v0.8.1 (was v0.7.1). See go-ocpp's RELEASE.md, sections v0.8.0 and v0.8.1.
  These are the changes ocppctl users can notice:
  - **Simulated station:** go-ocpp v0.8.0 bounds the functions registered with
    `ocpp.AfterResponse` that run at once (64 per client). Past the bound,
    `AfterResponse` returns false and the function does not run. The station sends its
    follow-ups (the remote start and stop, the report, the triggered message, the reset)
    this way after answering. When one is refused, the station now emits an `error`
    event saying so, as it already did for a full work queue, instead of dropping it
    without a trace.
  - **`--debug` frame traces:** go-ocpp v0.8.0 delivers frame observations from a
    bounded queue instead of on the connection's goroutine. A trace line can come
    slightly after the event it belongs to. Closing a client still delivers the queued
    traces before the command exits, within 500 ms.
  - **`server start`:** a session is removed when its connection closes. A session whose
    `connected` or `disconnected` handling still runs counts against `--max-stations`
    until it returns. go-ocpp's `Shutdown` waits for those handlers within ocppctl's 5 s
    shutdown bound. ocppctl's handlers only record and emit an event, so the events and
    their order are unchanged.

### Tests

- `internal/station`: `TestRefusedFollowUpReported`.

### Documentation

- docs/KNOWN_ISSUES.md: ocppctl requires go-ocpp v0.8.1.

---

## v0.6.3

**Date:** 2026-12-04
**Previous release:** v0.6.2

### Summary

Built on go-ocpp v0.7.1 (was v0.6.0), which fixes
[GHSA-vhgf-h95f-9v25](https://github.com/otfabric/go-ocpp/security/advisories/GHSA-vhgf-h95f-9v25).
`server start --max-stations` now also bounds the stations being authenticated. No
command, flag, exit code or JSON output changes.

### Changed

- Built on go-ocpp v0.7.1 (was v0.6.0) (go-ocpp RELEASE.md, v0.7.0 and v0.7.1). What
  reaches the tool:
  - **`server start`:** the CSMS counts the stations whose authentication has not
    finished against `--max-stations` (10000 when 0), and one source address (an IPv4
    address, or an IPv6 /64) has at most an eighth of them, at least one. A station past
    either bound is refused with HTTP 503 before its credentials are checked, as a
    station past `--max-stations` sessions already was, and without a `refused` event.
    ocppctl checks a password or a client certificate without waiting, so the bound
    matters only with a small `--max-stations` and many stations of one host connecting
    at the same moment. The help text and docs/server-config.md say so. The TLS
    handshake bound of go-ocpp v0.7.0 does not apply: ocppctl serves TLS itself.
  - **Simulated station and `client` commands:** go-ocpp v0.7.0 changes the contract of
    the client's state handler and of its `Metrics.OnConnect` and `OnDisconnect`
    (`### Breaking`): they run after the client's lock is released, possibly on another
    goroutine. The simulated station's state handler already used only its arguments,
    did not call the client and did not block, so its events are unchanged. The
    handshake recorder learnt the negotiated compression from `OnConnect`, which no
    longer always comes before `Connect` returns: `Dial` now waits for it, within the
    connect timeout, so that `compression` in `client probe` and in the station's
    `connected` event cannot be reported false for a connection that negotiated it.

### Tests

- `internal/conn`: `TestRecorderAwaitsOnConnect`.

### Documentation

- docs/KNOWN_ISSUES.md: ocppctl requires go-ocpp v0.7.1. docs/server-config.md and the
  help of `--max-stations`: the bound on stations being authenticated.

---

## v0.6.2

**Date:** 2026-11-30
**Previous release:** v0.6.1

### Summary

Built on go-ocpp v0.6.0 (was v0.5.0). No command, flag, exit code or JSON output changes.

### Changed

- Built on go-ocpp v0.6.0 (was v0.5.0) (go-ocpp RELEASE.md, v0.6.0), the library's release for otfabric/engineering policy 1.7. What reaches the tool:
  - A panic in a callback ocppctl gives go-ocpp on a connection's goroutines (the simulated station's state handler, the client's metrics recorder, the `--debug` frame trace, and the `server start` authenticator) is recovered and logged by the library instead of ending the process; on the server a panicking authenticator refuses the station with HTTP 500. ocppctl's own callbacks are not known to panic.
  - With `--debug`, the client's log lines of a connection on stderr carry a `session_id` (a random identifier per connection, as the server's already had). Its JSON output is unchanged.
  - The `server start` refusal events (`refused`, with identity, remote address and reason) are unchanged: ocppctl's reasons come from its own authenticator wrapper, not from go-ocpp's error texts, which changed in v0.6.0.
- The library's new message authorizer and decision observer (`WithMessageAuthorizer`, `WithDecisionObserver`) are not used by the tool.

### Build

- The release workflow uses `otfabric/.github` go-binary-release.yml v3.9.0 (was v3.8.0), which refuses draft release notes.

### Documentation

- docs/KNOWN_ISSUES.md: ocppctl requires go-ocpp v0.6.0.

---

## v0.6.1

**Date:** 2026-11-16
**Previous release:** v0.6.0

### Summary

Built on go-ocpp v0.5.0 (was v0.4.1). No command, flag or output changes.

### Changed

- Built on go-ocpp v0.5.0 (was v0.4.1) (go-ocpp RELEASE.md, v0.5.0). Its `### Breaking` entry (a `server.Secret` written by `encoding/json`, `encoding/xml` and `log/slog` comes out as `[redacted]`) does not reach the tool's output: ocppctl never writes a station's password, and its `refused` events carry only the identity, the remote address and the reason. The new `Client.Done` and `Client.Err` are not used by the tool.

### Documentation

- docs/KNOWN_ISSUES.md: ocppctl requires go-ocpp v0.5.0. README.md: the interoperability run of ocppctl v0.5.0 names go-ocpp v0.4.1 as the version it ran with, not as a requirement.

---

## v0.6.0

**Date:** 2026-11-15
**Previous release:** v0.5.1

### Summary

`--header-file` keeps handshake headers such as tokens off the command line.
What ocppctl reads from files, stdin and its peers is bounded, and documented
in SECURITY.md under Resource Limits.

### Added

- **`ocppctl client` (every command that connects):** `--header-file`, or
  `OCPPCTL_HEADER_FILE`: extra handshake headers from a file of `NAME=VALUE`
  lines, at most 64 KiB. Blank lines and `#` comments are skipped, and its
  headers come before those of `--header`. A malformed line is refused by its
  number, never shown (exit 3, `input_decode_failed`). A `--header` value is on
  the command line, which other local users can read in the process list: the
  help, README.md and SECURITY.md say so, and point to `--header-file`.
- **JSON results:** `received_dropped` (`client call` and the shortcuts) and
  `unexpected_dropped` (`client script`) count the CALLs and SENDs of the peer
  that were answered but not listed; omitted when there are none
  (docs/json-output.md). The text output then adds a line with the count.

### Changed

- **Input sizes:** `--payload @file` and `--payload -` (also of `validate`,
  `frame encode` and `server call`) are at most 68 KiB, what an OCPP-J frame
  carries (exit 3, `invalid_payload`); `--password-file` and `--header-file`
  at most 64 KiB (exit 3, `input_decode_failed`); station and CSMS models
  (`--config`) and scenarios at most 4 MiB, and a payload or answer file of a
  scenario at most 68 KiB (exit 3, `invalid_config`). Reading stops just past
  the limit.
- **CALLs received meanwhile:** `received` and `unexpected` list the first
  1000 CALLs and SENDs of the peer, as long as their payloads total at most
  8 MiB; the rest are answered as before and counted. A failed
  `expect_no_call` names the first 16 actions that arrived and counts the
  others.
- **`ocppctl server start --rate-limit`:** a number from 0 (no limit) to
  1000000 messages a second; any other value is refused before listening
  (exit 3, `invalid_input`).
- **Station model:** `power_w` and `remote_power_w` are numbers from 0 to
  10000000 W (10 MW); any other value is refused before connecting (exit 3,
  `invalid_config`).
- **`ocppctl client`:** a WebSocket closing handshake ends within 10 s, also
  when the CSMS does not complete it, as for the server; the HTTP transport of
  the connection is go-ocpp's own. `client probe` reports the same handshake
  details.
- **`ocppctl server start`:** returns once every station session has ended and
  its `disconnected` event is written, within the 10 s bound of the closing
  handshake. A station that connects while the server stops is refused with
  HTTP 503.
- **Control socket:** on Unix it has mode 0600 from the moment it exists.
  When its directory can be written by other users and has no sticky bit,
  `server start` prints a warning on stderr.

### Tests

- Fuzz targets `FuzzStationAnswer` and `FuzzCSMSAnswer` feed the answers of
  the built-in station and CSMS, from a seed of every CALL of every version
  (`testdata/answer-seeds.json`): every answer is a CALLRESULT that passes its
  response schema, or a CALLERROR.
- Every input limit has a boundary table and an allocation budget; the client
  closing handshake and the end of `server start` have tests of their own.

### Upgrade notes

- No exit code changes: an input outside a new limit is refused with exit 3
  and an existing error code. The limits are in SECURITY.md.

---

## v0.5.1

**Date:** 2026-11-15
**Previous release:** v0.5.0

No command or flag is added or changed.

### Changed

- Built on go-ocpp v0.4.1 (was v0.4.0) (go-ocpp RELEASE.md, v0.4.1). For the tool this means:
  - A message from the peer whose text is not valid UTF-8 ends the connection, and a JSON string with an unpaired surrogate escape is refused; before, such text was taken with replacement characters.
  - With a ping interval, a peer is not taken for lost while the tool is still working through messages it received.
  - A response time-out is also reported as a deadline that passed, and a call that was refused before it was sent is reported to the tool's call log.

---

## v0.5.0

**Date:** 2026-11-14
**Previous release:** v0.4.2

### Summary

Built on go-ocpp v0.4.0: bounded WebSocket closing handshakes, drains that a
station sending SENDs cannot hold, and stricter payload checks.

### Changed

- **`ocppctl server` and `ocppctl client`:** every WebSocket closing
  handshake ends within 10 s, after which the connection is closed;
  refusals made by the WebSocket upgrade close their connection, and the
  Origin check runs before authentication.
- **Shutdown:** a 2.1 station that keeps sending SENDs no longer keeps the
  server from shutting down.
- **Payloads:** a `null` element in an array of integers or strings is
  refused with TypeConstraintViolation, and an object that names a property
  twice with FormatViolation (FormationViolation in 1.6); DataTransfer
  `data` accepts `null`.
- **Calls:** a CALL whose response timeout or context ended before it was
  written is not sent.
- **Handshake headers:** extra headers are not sent after a redirect to
  another host.

### Fixed

- **`ocppctl server start --control-socket`:** a control connection accepted while the server was stopping no longer races with the shutdown.

### Interoperability

- `scripts/interop.sh` against ocpp-interop v0.10.0 again, on go-ocpp v0.4.0: the same results as v0.4.2 (2309 passed, 53 answered with a CALLERROR, 44 skipped, 3 failed on schema-invalid responses of ocpp-go (U1)).

### Dependencies

- github.com/otfabric/go-ocpp v0.3.3 -> v0.4.0.

---

## v0.4.2

**Date:** 2026-11-13
**Previous release:** v0.4.1

### Summary

`scripts/interop.sh` runs against ocpp-interop v0.10.0 (contract 0.8) and its eight reference implementations; ocppctl's code is unchanged, still on go-ocpp v0.3.3, the latest release.

### Changed

- **`scripts/interop.sh`:** the default ocpp-interop tag is v0.10.0 (was v0.5.3), and it also runs the cB-Sigma, ocpp-kit and seanlee0923/ocpp references, as CSMS and as station, in OCPP 1.6, 2.0.1 and 2.1. The ocpp-kit station has security profiles 1 to 3 only (contract 0.7), so it connects with profile 1; ocppctl's server, started with `--no-auth`, ignores the password.
- **`make build`** marks the commit `-dirty` when the working tree has changes, as `go build` does (#21). Release binaries are unchanged: the release workflow sets the commit.

### Interoperability

- Against ocpp-interop v0.10.0, every fixture sample in both directions (`reports/interop-v0.10.0.tsv`): of 2409 exchanges, 2309 passed, 53 were answered with a CALLERROR, 44 were skipped because the reference could not send the message, and 3 failed on schema-invalid responses of ocpp-go (U1). The five references of the v0.5.3 run give the same results except one more pass: CitrineOS v2.1.0 answers the 1.6 SecurityEventNotification. The new findings are U6 (ocpp-kit's NotifyWebPaymentStarted direction) and U7 (seanlee0923/ocpp has no 1.6 Security Whitepaper messages and no SEND), in docs/KNOWN_ISSUES.md.

### Documentation

- README.md, CONTRIBUTING.md and docs/KNOWN_ISSUES.md describe the new run, with the ocppctl and go-ocpp versions used.

---

## v0.4.1

**Date:** 2026-11-08
**Previous release:** v0.4.0

### Summary

Built on go-ocpp v0.3.3, and release binaries are built with the latest Go 1.26 patch release.

### Changed

- Built on go-ocpp v0.3.3 (was v0.2.0). v0.3.0 adds `ocpp.ConnInfo.Compression` and `server.Session.Compression()` (whether the WebSocket handshake negotiated permessage-deflate), additive and not used by ocppctl; v0.3.1 to v0.3.3 have no library code changes and qualify go-ocpp against ocpp-interop v0.6.2, v0.7.0 and v0.10.0. ocppctl behaves as before. `version` lists `go-ocpp 0.3.3`.
- Release binaries are built with the latest Go 1.26 patch release (otfabric/.github release workflow v3.6.0); they were built with the exact Go version in `go.mod` (1.26.0).

---

## v0.4.0

**Date:** 2026-11-07
**Previous release:** v0.3.0

### Summary

`version` prints one line, the same in every OT Fabric CLI, and `version --json` one JSON object; shell completion now covers every flag and argument.

### Changed

- **`version` output:** one line, `ocppctl 0.4.0 (tag v0.4.0, commit <full sha>, built <date>, go-ocpp 0.2.0, go1.26.x, linux/amd64)`; a build without a tag leaves out the tag part, and a build without injected metadata (`go build`, `go install`) reports the module version of a release or `dev`, and the VCS revision (with `-dirty`) the toolchain recorded. Was a multi-line `ocppctl version: …` block.
- **`version --json`** (new): one JSON line with the keys `name`, `version`, `tag`, `commit`, `built`, `libraries` (`name`, `version` of each OT Fabric library), `go`, `platform`, in that order and always present (docs/json-output.md). `OCPPCTL_FORMAT=json` prints the same.
- **Shell completion** (bash, zsh, fish, PowerShell) of every flag that takes a value: new completion of the `<Action>` argument of `client call`, `client send`, `server call` and `validate` and of `frame encode --action` (the actions of `--ocpp-version` the command can send, every version without it), `frame encode --error-code` (the CALLERROR codes of the version), and `.yaml` scenarios for `client script`; files of their type for the file flags, and no file names for addresses, numbers and other free values. The arguments of commands that take none complete no file names either.
- **Makefile:** injects the version and tag only when HEAD is exactly on a tag (any other build reports `dev`), the version without the leading `v`, and the full commit SHA, as the release workflow does.

### Upgrade notes

- A script that parsed the old multi-line `version` output should read `version --json` instead.

### Tests

- Version line with and without a tag, development fallback, JSON key order and values, `--json` and `OCPPCTL_FORMAT`.
- `__complete` for the four shells and for flags of every command group; a walk of the command tree fails for a flag that takes a value without completion, and for one whose usage lists values that completes none.

---

## v0.3.0

**Date:** 2026-11-05
**Previous release:** v0.2.2

### Summary

Built on go-ocpp v0.2.0. A SAST review (gosec and opengrep, 16 findings to 0: fourteen fixed in code, one recorded as a false positive and one as an accepted risk in sast-triage) and a hardening pass against hostile stations, hostile CSMSs and malformed input: 20 defects fixed, each with a test that failed before the fix, and seven new fuzz targets.

### Changed

- **New exit code:** `station_busy` (exit 4). `server call` returns it when more than 64 CALLs to the same station are waiting to be sent: this one was not sent, and trying again later is safe. It used to exit 10 with `internal_unexpected`.
- **Text and table output escape control characters.** Strings a peer chose (identities, action names, CALLERROR descriptions, certificate names, step messages, the `--debug` trace) can no longer move the cursor, recolour the terminal or add lines. Control characters show as `\xNN`. In `server start` events, an identity or action with control characters or spaces is quoted. JSON output is unchanged.
- **Text output keeps payloads as sent.** Payloads are compacted or indented without re-encoding them, so integers above 2^53 are not rounded and key order is kept.
- **`server start` stops when its output fails** (for one, a full disk). It exits 10 with `output_write_failed` instead of serving stations with nobody watching.
- **Refused HTTP requests close their connection** (wrong path, `--allow`), and idle connections are closed after the handshake timeout.
- **`frame decode -` reads at most one frame** from stdin. More is `protocol_violation`, exit 3.
- **A scenario step's `timeout` may be longer than `--timeout`.** Before, the step was cut off at `--timeout`.
- **Scenario conditions need a value.** `{regex: }`, `{present: ~}`, `{one_of: ~}`, a condition with two operators and `payload: "@"` were accepted and checked nothing. They are now scenario errors (exit 3, `invalid_config`).
- **Station models:** `power_w` must be finite, and `remote_power_w` non-negative and finite.
- **Errors no longer repeat a secret.** Credentials in a malformed `--url` are redacted. A malformed `--header` error names the header, not its value.

### Fixed

- `--url ws://h/CS{0..99999999999999999999}` and other huge station ranges no longer panic or loop forever.
- A heartbeat or boot interval from the CSMS that overflows a duration is capped. It used to wrap and make the station heartbeat several times a second.
- A station whose boot is Pending waits the CSMS's interval. Before, every TriggerMessage restarted the wait, and the station re-sent BootNotification at once.
- A huge `timeout_ms` on the control socket no longer fails the CALL at once.
- `server stations` works with very long OCPP 1.6 identities.
- A passwords file saved with a byte order mark works. A line over 64 KiB is `input_decode_failed` with the line number.

### Security

- gosec and opengrep at low/low: 16 findings to 0. File reads are cleaned with `filepath.Clean`. The flag binder no longer converts integer types. Two findings are recorded in otfabric/sast-triage: the name of the `OCPPCTL_PASSWORD` variable (G101) as a false positive, and scenario payload files that may lie outside the scenario's directory (G703), as docs/scenarios.md documents, as an accepted risk. A scenario reads the files it names: review a scenario from someone else as you would a script.
- Go 1.26 floor kept; `go fix` applied. CI and release workflows on otfabric/.github v3.3.1.

### Interoperability

- `scripts/interop.sh` defaults to ocpp-interop v0.5.3. Of 1218 exchanges, 1154 passed, 29 were answered with a CALLERROR, 32 were skipped and 3 failed, the same as with v0.4.1. The 3 failures are ocpp-go's schema-invalid 2.0.1 responses (`reports/interop-v0.5.3.tsv`).

---

## v0.2.2

**Date:** 2026-10-31
**Previous release:** v0.2.1

### Changed

- Policy 1.2: build output in `bin/` and `release/`, a per-package coverage floor, and more tests and CI. No change in behaviour.
- Built on go-ocpp v0.1.5.

---

## v0.2.1

**Date:** 2026-10-31
**Previous release:** v0.2.0

### Summary

Builds on go-ocpp v0.1.4. No command changes.

---

## v0.2.0

**Date:** 2026-10-30
**Previous release:** v0.1.1

### Summary

**Breaking for scripts:** the exit codes follow the OT Fabric organisation table (ADR-0006 of otfabric/engineering). Nothing else changes in the commands.

### Exit codes

| Case | Old | New | JSON error |
|---|---|---|---|
| `context_canceled` (interrupted before a result) | 10 | 130 | kind `interrupted`, was `internal` |

Every other exit code is unchanged. See [docs/exitcodes.md](docs/exitcodes.md).

### Environment

`OCPPCTL_FORMAT` is now the canonical name of the format variable; `OCPPCTL_OUTPUT_FORMAT` stays accepted, and `OCPPCTL_FORMAT` wins when both are set.

---

## v0.1.1

**Date:** 2026-10-19  
**Previous release:** v0.1.0

### Summary

ocppctl moves to [go-ocpp](https://github.com/otfabric/go-ocpp) v0.1.3, which fixes the three go-ocpp bugs found while building ocppctl, and is qualified against the five reference implementations of [ocpp-interop](https://github.com/otfabric/ocpp-interop) v0.4.1, CitrineOS among them. Every known issue, limitation and open question, with its root cause, is in [docs/KNOWN_ISSUES.md](docs/KNOWN_ISSUES.md).

### Fixed

- **Frames lost on close (G1, go-ocpp v0.1.2).** A SEND queued just before a graceful close, or the answer to a CALL from the peer (a Reset) right before the connection closed, could be lost. ocppctl's own workaround (counting written frames through the frame observer) is removed: every connection now closes with go-ocpp's graceful `Shutdown`, which drains first.
- **`20000.0` refused for an integer field (G2, go-ocpp v0.1.2).** EVerest libocpp's 2.0.1 NotifyEVChargingNeeds was refused by `server start`; it is now accepted, as the draft-06 OCA schemas allow. The draft-04 OCPP 1.6 core schemas still refuse it, as draft-04 requires.
- **A SEND dropped when the peer closes right after it (G3, go-ocpp v0.1.3).** SENDs received before the end of a connection are always delivered.

### Changed

- **`client run`:** after a Reset the simulated station is gone for 2 s before it connects again, as a charger that restarts. An immediate reconnection could be mistaken by a CSMS for the connection it had not finished closing (seen with CitrineOS).
- **`client script`:** when a scenario ends, a CALL from the CSMS held for a step that never ran gets the default answer and is listed as unexpected, so the connection closes gracefully at once.
- **`scripts/interop.sh`:** ocpp-interop v0.4.1 by default, with CitrineOS as a fifth reference (a CSMS for 1.6, 2.0.1 and 2.1). It waits until a reference CSMS has handled a close before it connects again, and until the simulated station has booted again after a Reset. A message the reference never sent (no API for it, its library cannot encode it, it refused the payload), as ocppctl's event log shows, is a skip with the reference's reason, not a failure.

### Quality

- **Interoperability:** against ocpp-interop v0.4.1 (results in `reports/interop-v0.4.1.tsv`, run with go-ocpp v0.1.2; v0.1.3 changes only the delivery of a SEND received right before a close), every fixture sample in both directions: ocppctl as the station against the CSMSs of mobilityhouse (1.6, 2.0.1, 2.1), ChargeTime (1.6, 2.0.1), lorenzodonini (1.6, 2.0.1) and CitrineOS (1.6, 2.0.1, 2.1), and the stations of mobilityhouse, ChargeTime, lorenzodonini and EVerest libocpp (1.6, 2.0.1, 2.1) against ocppctl's server. Of 1218 exchanges, **1154 passed**, 29 were answered with a CALLERROR (9 of them ocppctl's own NotSupported for the PKI and VAT services it does not have), 32 were skipped because the reference did not send the message, and **3 failed**: ocpp-go's schema-invalid 2.0.1 responses, which ocppctl refuses. In v0.1.0 (ocpp-interop v0.3.1, four references): 999 passed, 11 CALLERROR, 8 failed.
- **Tests:** whole-module statement coverage 89.3% (floor 85%). New tests for the `--debug` frame trace, a scenario ending with a held CALL, and a station stopped while it restarts; `make stress` passes.

---

## v0.1.0

**Date:** 2026-10-18  
**Previous release:** none

### Summary

First release. ocppctl is a command-line tool for **OCPP 1.6J, 2.0.1 and 2.1** in both roles: a **Charging Station** that probes a CSMS, sends any message, runs simulated stations from a model and runs scenarios with expectations, and a **CSMS** that accepts stations, answers them from a model, streams what they send and sends them CALLs. Offline commands validate payloads, decode and encode frames and compute certificate hashes. Built on [go-ocpp](https://github.com/otfabric/go-ocpp) v0.1.1; every message is validated against the OCA schemas in both directions.

### Highlights

- **Connecting:** **`--url ws[s]://host[:port]/path/<identity>`**, **`--ocpp-version`** (the versions to offer, default `2.1,2.0.1,1.6`; the CSMS picks one), security profiles 0 to 3 with **`--insecure-transport`**, **`--password-file`** or **`OCPPCTL_PASSWORD`** (never a flag value or the URL), **`--tls-ca`**, **`--tls-cert`**, **`--tls-key`**, **`--tls-server-name`**; **`--compression`**, **`--header`**, **`--timeout`**, **`--connect-timeout`**. TLS 1.2 minimum, and verification cannot be turned off.
- **`client probe`:** Connects and reports the negotiated version, TLS version, cipher suite and CSMS certificate, the authentication, compression and handshake time, without sending a message. **`--each-version`** tries each version on its own. A refused handshake reports its HTTP status and meaning (401, 403, 404, 409, 400, 503).
- **`client call <Action>`:** One CALL with **`--payload`** (JSON, `@file` or `-`), validated against the schema of the negotiated version before it is sent (before connecting with one `--ocpp-version`); the response is validated too. **`--raw`** sends an unvalidated payload. **`--boot`** sends a BootNotification first and requires Accepted (**`--boot-vendor`**, **`--boot-model`**). A state-changing CALL without a response exits 5 with `outcome_unknown` and is never resent. CALLs the CSMS sends meanwhile are answered with a schema-valid default and listed.
- **`client send <Action>`:** One OCPP 2.1 SEND.
- **Shortcuts:** **`client boot`**, **`heartbeat`**, **`authorize`**, **`status`**, **`meter`**, **`data-transfer`**, **`transaction start`** and **`transaction stop`** build the payload for the version the CSMS picks (StartTransaction/StopTransaction in 1.6, TransactionEvent Started/Ended in 2.x). **`--payload-only`** prints the payload for one version, to pipe into `client call`.
- **`client run`:** A simulated station from a YAML or JSON model (**`--config`**, or the built-in one): BootNotification until Accepted, honouring Pending and Rejected; StatusNotifications; heartbeats at the CSMS's interval; charging sessions with meter values; built-in behaviours for remote start and stop, Reset, TriggerMessage, GetConfiguration/ChangeConfiguration, GetVariables/SetVariables/GetBaseReport, SetVariableMonitoring/ClearVariableMonitoring, GetLocalListVersion, GetTransactionStatus, CustomerInformation, ClearTariffs and UnpublishFirmware; per-action answers from the model. Reconnects with the OCPP back-off unless **`--no-reconnect`**; **`--ping-interval`**, **`--duration`**. A **`{N..M}`** identity range runs many stations, **`--stagger`** apart, with a summary of calls, latency and errors; exit 7 when some failed.
- **`client script <file>`:** Scenarios of `call`, `send`, `wait_for`, `expect_no_call`, `sleep`, `disconnect` and `reconnect` steps; expectations by path with equality, `regex`, `present` and `one_of`; `expect_error`; `save` and variables (`${now}`, `${uuid}`, `${identity}`, **`--var`**); payload files; CALLs from the CSMS that arrive early held for their step, a CALL out of order with a `wait_for` failing it at once instead of at its timeout, others answered and listed as unexpected. **`--keep-going`**; exit 0 when every step passed, 7 when some failed.
- **`client generate-config`:** Writes the commented station model, as YAML or JSON.
- **`server start`:** A CSMS for all three versions (**`--ocpp-version`**), on **`--listen`** and **`--path`**: security profiles 0 to 3 with **`--no-auth`**, passwords from the model or **`--passwords-file`**, **`--tls-cert`**/**`--tls-key`** and **`--tls-client-ca`** (identity = certificate CN); a model (**`--config`**) for the boot status and interval per station, the token list, the 1.6 transaction ids and per-action, per-version, per-station answers; **`--allow`**, **`--max-stations`**, **`--ping-interval`**, **`--rate-limit`**, **`--rate-burst`**, **`--duration`**. Every connection, refusal, message and answer is an event on stdout.
- **`server call <Action>`** and **`server stations`:** Send a CALL to a connected station, or list the stations, through the server's control socket (**`--control-socket`**, `ocppctl.sock` in the working directory by default, mode 0600). A CALL that may change the station needs **`--yes`**.
- **`server generate-config`:** Writes the commented CSMS model, as YAML or JSON.
- **`actions`**, **`validate`**, **`frame decode|encode`**, **`cert hash`:** The actions of a version with their sender and kind; schema validation of a request or response (exit 3 when invalid, with the field, the reason and the CALLERROR code); the OCPP-J frame codec; the CertificateHashData of a certificate, with **`--issuer`** and **`--hash sha256|sha384|sha512`**.
- **Output:** **`--format text|json|table`** on every command; streams write JSON Lines. A single JSON error object on failure with `--format json`, with an `ocpp` object for CALLERRORs, schema violations and refused handshakes, and stable exit codes (0, 2, 3, 4, 5, 6, 7, 10). The JSON shapes and exit codes are documented in **`docs/json-output.md`** and **`docs/exitcodes.md`**; the station model, scenarios and the CSMS in **`docs/station-model.md`**, **`docs/scenarios.md`** and **`docs/server-config.md`**.
- **Environment:** Most flags have an **`OCPPCTL_*`** variable; a flag wins over the environment. **`OCPPCTL_PASSWORD`** holds the password itself and is read when the command runs.
- **`--debug`:** Traces every frame sent and received and go-ocpp's log, and shows the causes of an error. Handshake headers and credentials are not traced.
- **Completion:** bash, zsh, fish and PowerShell; flags with a fixed set of values complete to those values.

### Limitations

Every limitation, known issue and open question of this release, with its status, is in **[docs/KNOWN_ISSUES.md](docs/KNOWN_ISSUES.md)**. In short:


- **No `example` command.** go-ocpp v0.1.1 exports no generator of example payloads; `--payload-only` of the shortcuts and the payloads in `examples/` are the starting points.
- **`server` sends no SENDs** (OCPP 2.1) to stations: `server call` sends CALLs only.
- **The 1.6 transaction ids of `server` restart from `transactions.first_id`** every time the server starts, and are shared by all stations. Nothing the server learns is persisted.
- **The CSMS answers Get15118EVCertificate, GetCertificateChainStatus and VatNumberValidation with the CALLERROR `NotSupported`**: it has no PKI and no VAT service. A model can answer them with a fixed response.
- **The simulated station's built-in behaviours are the listed set** (see `docs/station-model.md`). Everything else is answered with the first schema-valid answer (`{}` or status Accepted) and has no effect: a SetChargingProfile is not stored and GetCompositeSchedule is not computed from it, a ChangeAvailability does not change a connector, an UpdateFirmware or GetLog starts no transfer and no status notifications. A 1.6 Reset and a 2.x Immediate Reset are carried out at once; a 2.x OnIdle Reset waits for the last session. The station does not Authorize before a session, and the device model and configuration values do not change its behaviour, except the heartbeat interval.
- **No OCPP 1.6 Security Whitepaper extensions are simulated** beyond what the generic call and answers cover: ExtendedTriggerMessage, SignCertificate/CertificateSigned, InstallCertificate, GetInstalledCertificateIds, DeleteCertificate, SignedUpdateFirmware and GetLog can be sent with `client call` and `server call`, and are answered by defaults or the model, not by a certificate store or a log.
- **One connection per one-shot command.** `client call` and the shortcuts connect, send and disconnect; a CSMS that requires an accepted boot on the same connection needs `--boot`.
- **Simulated stations of a range share one model and one password.**

### Known issues

- **go-ocpp v0.1.1 refuses a JSON number with a fraction part such as `20000.0` for an integer field** (TypeConstraintViolation), where the OCA schemas accept it. A NotifyEVChargingNeeds from EVerest libocpp 2.0.1 is refused for this reason. To be fixed in go-ocpp.

### Quality

- **Tests:** Whole-module statement coverage above the 85% floor enforced by **`make coverage`** (`COVERAGE_MIN`). Every command is tested through the real command tree, in process, against go-ocpp's `ocpptest` CSMS and stations (`internal/testcsms`) and against ocppctl's own server, in every version, over ws:// and TLS, in all three output formats, with its exit codes.
- **Interoperability:** Run against [ocpp-interop](https://github.com/otfabric/ocpp-interop) v0.3.1 with **`scripts/interop.sh`** (results in `reports/interop-v0.3.1.tsv`), with every fixture sample in both directions: ocppctl as the station against the CSMSs of mobilityhouse (1.6, 2.0.1, 2.1), ChargeTime (1.6, 2.0.1) and lorenzodonini (1.6, 2.0.1), and the stations of mobilityhouse, ChargeTime, lorenzodonini and EVerest libocpp (1.6, 2.0.1, 2.1) against ocppctl's server. 999 exchanges passed, 11 were answered with a CALLERROR and 8 failed, all explained:
  - ocppctl's CSMS answers Get15118EVCertificate, GetCertificateChainStatus and VatNumberValidation with `NotSupported` (see Limitations);
  - NotifyEVChargingNeeds from EVerest 2.0.1 is refused with TypeConstraintViolation (see Known issues);
  - upstream: the lorenzodonini 2.0.1 station sends schema-invalid responses to Reset and SetNetworkProfile (`statusInfo: null`) and GetCompositeSchedule (an extra `evseId`), which ocppctl reports as `invalid_response`; the mobilityhouse 2.1 station rejects the BatterySwap fixture; the mobilityhouse and EVerest adapters cannot send the 2.1 SEND NotifyPeriodicEventStream; EVerest 2.1 cannot send GetCertificateChainStatus and ReportDERControl, and answers NotifyWebPaymentStarted with `NotImplemented`.
- **Hardware-free:** The test suite needs no charger and no network beyond the loopback interface.

---
