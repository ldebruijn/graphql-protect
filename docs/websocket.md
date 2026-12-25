# WebSocket

GraphQL Protect can proxy GraphQL over WebSocket, which is commonly used for subscriptions. This is disabled by default, connection attempts are then answered with a `400`.

<!-- TOC -->

## Configuration

```yaml
websocket:
  # Enable proxying of WebSocket connections
  enabled: true
```

Connections are accepted on `web.path`, and forwarded to `target.host`.

## Supported protocols

* [`graphql-transport-ws`](https://github.com/enisdenjo/graphql-ws/blob/master/PROTOCOL.md), used by the `graphql-ws` library
* [`graphql-ws`](https://github.com/apollographql/subscriptions-transport-ws/blob/master/PROTOCOL.md), the legacy protocol used by the `subscriptions-transport-ws` library

The client must offer at least one of these in the `Sec-WebSocket-Protocol` header, and the upstream must select one of them.

## How are operations protected?

Every operation sent over a connection is validated individually, with the same configuration as HTTP requests: trusted documents, max tokens, max aliases, max depth, schema validation and access logging. Upstream errors are obfuscated, and field suggestions blocked, in the same way as well.

When an operation is rejected, the client receives an `error` message for that operation. The connection, and other operations on it, continue. Only the validated operation is sent to the upstream, unknown fields in the payload are dropped.

Some options behave differently for WebSocket connections:

* `max_batch` does not apply, as these protocols do not support batching
* `web.request_body_max_bytes` limits the size of each message sent by the client, a larger message closes the connection
* `web.write_timeout` limits how long sending a single message may take, not how long a connection may exist
* `target.timeout` limits how long the upstream may take to accept a connection
* `obfuscate_upstream_errors` also removes the reason when the upstream closes a connection, the close code is preserved

GraphQL Protect does not limit the number of connections, or the number of operations on a connection.

## Origin validation

Browsers do not apply CORS to WebSocket connections. GraphQL Protect forwards the `Origin` header, and only accepts a connection after the upstream has accepted it. If you authenticate using cookies, make sure your upstream validates the `Origin` header.

## Metrics

```
graphql_protect_websocket_active_connections{}
graphql_protect_websocket_operations_count{result}
```

| `result`   | Description                                             |
|------------|---------------------------------------------------------|
| `allowed`  | The operation was valid, and sent to the upstream       |
| `rejected` | The operation was invalid, and not sent to the upstream |

WebSocket connections are not included in `graphql_protect_http_duration_seconds`.
