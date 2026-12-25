package websocket

import (
	"log/slog"
	"testing"

	"github.com/ldebruijn/graphql-protect/internal/business/rules/block_field_suggestions"
	"github.com/ldebruijn/graphql-protect/internal/business/rules/obfuscate_upstream_errors"
	"github.com/stretchr/testify/assert"
)

func Test_responseProcessor_process(t *testing.T) {
	tests := []struct {
		name      string
		obfuscate bool
		raw       string
		want      string
	}{
		{name: "results without errors are untouched", obfuscate: true, raw: `{"type":"next", "id":"1","payload":{"data":{"b":9007199254740993,"a":1}}}`, want: `{"type":"next", "id":"1","payload":{"data":{"b":9007199254740993,"a":1}}}`},
		{name: "other messages are untouched", obfuscate: true, raw: `{"type":"ka"}`, want: `{"type":"ka"}`},
		{name: "obfuscates errors in results", obfuscate: true, raw: `{"id":"1","type":"next","payload":{"data":null,"errors":[{"message":"secret"}]}}`, want: `{"id":"1","type":"next","payload":{"data":null,"errors":[{"message":"Error(s) redacted"}]}}`},
		{name: "obfuscates a list of errors", obfuscate: true, raw: `{"id":"1","type":"error","payload":[{"message":"secret"}]}`, want: `{"id":"1","type":"error","payload":[{"message":"Error(s) redacted"}]}`},
		{name: "obfuscates a single error", obfuscate: true, raw: `{"id":"1","type":"error","payload":{"message":"secret","extensions":{"code":"secret"}}}`, want: `{"id":"1","type":"error","payload":{"message":"Error(s) redacted"}}`},
		{name: "obfuscates nested errors", obfuscate: true, raw: `{"id":"1","type":"error","payload":{"errors":[{"message":"secret"}]}}`, want: `{"id":"1","type":"error","payload":{"errors":[{"message":"Error(s) redacted"}]}}`},
		{name: "obfuscates plain text errors", obfuscate: true, raw: `{"type":"connection_error","payload":"secret"}`, want: `{"type":"connection_error","payload":{"message":"Error(s) redacted"}}`},
		{name: "masks field suggestions", raw: `{"id":"1","type":"error","payload":[{"message":"Did you mean secret?"},{"message":"other"}]}`, want: `{"id":"1","type":"error","payload":[{"message":"[redacted]"},{"message":"other"}]}`},
		{name: "masks field suggestions in a single error", raw: `{"id":"1","type":"error","payload":{"message":"Did you mean secret?","code":"x"}}`, want: `{"id":"1","type":"error","payload":{"message":"[redacted]","code":"x"}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &responseProcessor{
				log:                     slog.Default(),
				blockFieldSuggestions:   block_field_suggestions.NewBlockFieldSuggestionsHandler(block_field_suggestions.DefaultConfig()),
				obfuscateUpstreamErrors: obfuscate_upstream_errors.NewObfuscateUpstreamErrors(tt.obfuscate),
				logGraphqlErrors:        true,
			}
			got, err := p.process([]byte(tt.raw))
			assert.NoError(t, err)
			assert.JSONEq(t, tt.want, string(got))
			if tt.name == "results without errors are untouched" {
				assert.Equal(t, tt.raw, string(got))
			}
		})
	}
}
