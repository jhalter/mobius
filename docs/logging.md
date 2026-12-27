# Logging

By default Mobius logs at `info` level to stdout. Use `-log-level debug` for more detail, and
`-log-file <path>` to also write a rotating log file.

## Output formats

In a terminal, Mobius shows a startup banner with the server name, ports, and configuration
directory. [Charm Log](https://github.com/charmbracelet/log) then displays each event with a short
timestamp, a colored log level, and the message followed by its fields. Use `-t` with
`docker run` or `container run` to get this view in a container. Set `NO_COLOR=1` for plain text.

Piped or redirected stdout and `TERM=dumb` keep the structured key/value format. The rotating log
written by `-log-file` always uses that format, even in a terminal.

## Connection logs

Hotline control connections include `remote_addr` on their connection, authentication, and request
events. Use `remote_addr` (IP and source port) to correlate events for a connection.

Each connection ends with a `Connection closed` summary containing its last `stage`,
`handshake_ok`, `authenticated`, `requests_received`, `requests_handled`, `duration_ms`, and
`reason`. For example, a client that completes the handshake and disconnects without sending a
login produces an INFO summary like:

```text
msg="Connection closed" remote_addr=192.0.2.1:52256 stage=login handshake_ok=true authenticated=false requests_received=0 requests_handled=0 duration_ms=12 reason=peer_closed
```

Truncated transactions are WARN events with `buffered_bytes` and `expected_bytes`. Oversized or
malformed transactions have distinct reasons; resets and timeouts keep the underlying error.

The server reads client requests of up to 64 KiB (65,536 bytes, header included). A client that
sends a larger one is disconnected, and the event has `reason=transaction_too_large`. The limit
does not apply to file transfers, which use their own connection.

A request may arrive in parts, each behind a header of its own, and is handled once its parts are all
there. The parts held of unfinished requests count toward the same 64 KiB, and a connection may have
16 requests unfinished at once; a client that exceeds either is disconnected with
`reason=transaction_too_large` or `reason=too_many_unfinished_transactions`. A part that says it
holds no data ends the connection with `reason=empty_transaction_part`.

A client that exceeds `MaxTransactionsPerMinute` is banned with a `Banning client for flooding`
WARN event, and its connection closes with `reason=transaction_flood`.

Payloads and passwords are not included in these diagnostics.

### Authentication and agreement

`Authentication succeeded` is emitted once when credentials verify. Agreement acceptance is logged
separately as `Agreement accepted`; authentication alone does not mean a client has completed
session setup or issued any requests.

### Requests

After login, Mobius logs each request before the handler runs, with the operation as the message
(for example, `msg="Get user list"`) and a `transaction_id`.

- Panics are logged as `Request failed`.
- Unsupported requests are logged as `Request rejected` with the numeric `transaction_type`.
- Routine keepalive events are not logged, but are included in the counters below.

`requests_received` counts decoded post-login transactions, including keepalives and unsupported
requests. `requests_handled` counts handlers that returned normally, including those generating
error replies.

### Write failures

Neither a request log nor the `requests_handled` count proves the response was delivered. The
asynchronous writer logs `Transaction write failed` with the transaction ID if a socket write
fails. Unexpected write failures are WARN events. Closed-connection errors caused by deliberate
disconnects or server shutdown are DEBUG events.
