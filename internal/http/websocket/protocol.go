package websocket

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ldebruijn/graphql-protect/internal/business/gql"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

const (
	// protocolTransportWS is the current protocol, implemented by the `graphql-ws` library.
	// https://github.com/enisdenjo/graphql-ws/blob/master/PROTOCOL.md
	protocolTransportWS = "graphql-transport-ws"
	// protocolLegacyWS is the older protocol, implemented by the `subscriptions-transport-ws` library.
	// https://github.com/apollographql/subscriptions-transport-ws/blob/master/PROTOCOL.md
	protocolLegacyWS = "graphql-ws"
)

var (
	errInvalidMessage   = errors.New("invalid message")
	errMissingID        = errors.New("operation requires a non-empty id")
	errMissingQuery     = errors.New("operation requires a query")
	errUnsupportedFrame = errors.New("only text messages are supported")
)

// clientMessageTypes lists what clients may send per protocol, the value tells whether it carries an operation.
// Anything else is refused, so an operation can never reach the upstream without being validated.
var clientMessageTypes = map[string]map[string]bool{
	protocolTransportWS: {
		"connection_init": false,
		"ping":            false,
		"pong":            false,
		"complete":        false,
		"subscribe":       true,
	},
	protocolLegacyWS: {
		"connection_init":      false,
		"connection_terminate": false,
		"stop":                 false,
		"start":                true,
	},
}

type message struct {
	ID      json.RawMessage `json:"id,omitempty"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// operation is the payload of a message that executes a GraphQL operation.
type operation struct {
	data       gql.RequestData
	variables  json.RawMessage
	extensions map[string]json.RawMessage
}

// parseMessage decodes a message by its exact, case-sensitive keys.
// Decoding into a struct would match keys case-insensitively, which other GraphQL servers do not do.
func parseMessage(raw []byte) (message, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return message{}, errInvalidMessage
	}

	msg := message{ID: fields["id"], Payload: fields["payload"]}
	if err := json.Unmarshal(fields["type"], &msg.Type); err != nil {
		return message{}, errInvalidMessage
	}
	return msg, nil
}

// parseClientMessage returns the message, and its operation if it carries one.
func parseClientMessage(protocol string, raw []byte) (message, *operation, error) {
	msg, err := parseMessage(raw)
	if err != nil {
		return message{}, nil, err
	}

	hasOperation, ok := clientMessageTypes[protocol][msg.Type]
	if !ok {
		return message{}, nil, fmt.Errorf("%w: unknown type", errInvalidMessage)
	}
	if !hasOperation {
		return msg, nil, nil
	}

	var id string
	if err := json.Unmarshal(msg.ID, &id); err != nil || id == "" {
		return message{}, nil, errMissingID
	}

	op, err := parseOperation(msg.Payload)
	if err != nil {
		return message{}, nil, err
	}
	return msg, op, nil
}

func parseOperation(payload json.RawMessage) (*operation, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, fmt.Errorf("%w: payload must be an object", errInvalidMessage)
	}

	op := &operation{variables: fields["variables"]}

	for key, target := range map[string]any{
		"query":         &op.data.Query,
		"operationName": &op.data.OperationName,
		"variables":     &op.data.Variables,
		"extensions":    &op.extensions,
	} {
		if value, ok := fields[key]; ok {
			if err := json.Unmarshal(value, target); err != nil {
				return nil, fmt.Errorf("%w: invalid %s", errInvalidMessage, key)
			}
		}
	}

	if value, ok := op.extensions["persistedQuery"]; ok {
		if err := json.Unmarshal(value, &op.data.Extensions.PersistedQuery); err != nil {
			return nil, fmt.Errorf("%w: invalid persistedQuery", errInvalidMessage)
		}
	}
	return op, nil
}

// encode builds the payload for the upstream out of the validated data only.
// The original payload is never forwarded, as the upstream may interpret duplicate or unknown keys differently.
func (o *operation) encode(validated gql.RequestData) (json.RawMessage, error) {
	payload := map[string]any{"query": validated.Query}

	if validated.OperationName != "" {
		payload["operationName"] = validated.OperationName
	}
	if len(o.variables) > 0 {
		payload["variables"] = o.variables
	}
	if validated.Extensions.PersistedQuery == nil {
		delete(o.extensions, "persistedQuery")
	}
	if len(o.extensions) > 0 {
		payload["extensions"] = o.extensions
	}

	return json.Marshal(payload)
}

// errorMessage informs the client that a single operation is refused, other operations on the connection continue.
func errorMessage(protocol string, id json.RawMessage, errs gqlerror.List) ([]byte, error) {
	var payload any = errs
	if protocol == protocolLegacyWS {
		// the legacy protocol expects a single error object, its clients also understand a list in `errors`
		payload = map[string]any{"message": errs[0].Message, "errors": errs}
	}

	bts, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return json.Marshal(message{ID: id, Type: "error", Payload: bts})
}
