package websocket

import (
	"encoding/json"
	"log/slog"

	"github.com/ldebruijn/graphql-protect/internal/business/rules/block_field_suggestions"
	"github.com/ldebruijn/graphql-protect/internal/business/rules/obfuscate_upstream_errors"
)

// responseProcessor applies the same protections to upstream messages as the HTTP proxy does to responses.
type responseProcessor struct {
	log                     *slog.Logger
	blockFieldSuggestions   *block_field_suggestions.BlockFieldSuggestionsHandler
	obfuscateUpstreamErrors *obfuscate_upstream_errors.ObfuscateUpstreamErrors
	logGraphqlErrors        bool
}

// process returns the message to send to the client. Messages without errors are returned untouched.
func (p *responseProcessor) process(raw []byte) ([]byte, error) {
	msg, err := parseMessage(raw)
	if err != nil {
		return nil, err
	}

	switch msg.Type {
	case "next", "data":
		msg.Payload, err = p.processResult(msg.Payload)
	case "error", "connection_error":
		msg.Payload, err = p.processError(msg.Payload)
	default:
		return raw, nil
	}
	if err != nil {
		return nil, err
	}
	if msg.Payload == nil {
		return raw, nil
	}
	return json.Marshal(msg)
}

// processResult handles an execution result, it returns nil if there is nothing to change.
func (p *responseProcessor) processResult(payload json.RawMessage) (json.RawMessage, error) {
	var result map[string]json.RawMessage
	if err := json.Unmarshal(payload, &result); err != nil {
		return nil, err
	}

	var errs any
	if value, ok := result["errors"]; ok {
		if err := json.Unmarshal(value, &errs); err != nil {
			return nil, err
		}
	}
	if errs == nil {
		return nil, nil
	}

	// only the errors are decoded, so data keeps its exact representation
	bts, err := json.Marshal(p.processErrors(errs))
	if err != nil {
		return nil, err
	}
	result["errors"] = bts
	return json.Marshal(result)
}

// processError handles a payload that is an error by itself: a list of errors, a single error,
// or an object with `errors`, depending on the protocol and the server.
func (p *responseProcessor) processError(payload json.RawMessage) (json.RawMessage, error) {
	if len(payload) == 0 {
		return nil, nil
	}

	var decoded any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nil, err
	}

	switch value := decoded.(type) {
	case []any:
		decoded = p.processErrors(value)
	case map[string]any:
		if value["errors"] != nil {
			value["errors"] = p.processErrors(value["errors"])
		}
		if _, ok := value["message"]; ok || value["errors"] == nil {
			decoded = first(p.processErrors([]any{value}))
		}
	default:
		decoded = first(p.processErrors([]any{map[string]any{"message": value}}))
	}
	return json.Marshal(decoded)
}

func (p *responseProcessor) processErrors(errs any) any {
	if p.logGraphqlErrors {
		p.log.Info("Graphql error", "body", errs)
	}

	body := map[string]interface{}{"errors": errs}
	if p.blockFieldSuggestions.Enabled() {
		body = p.blockFieldSuggestions.ProcessBody(body)
	}
	if p.obfuscateUpstreamErrors.Enabled() {
		body = p.obfuscateUpstreamErrors.ProcessBody(body)
	}
	return body["errors"]
}

func first(errs any) any {
	switch list := errs.(type) {
	case []any:
		return list[0]
	case []map[string]interface{}:
		return list[0]
	}
	return errs
}
