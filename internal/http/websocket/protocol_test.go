package websocket

import (
	"testing"

	"github.com/ldebruijn/graphql-protect/internal/business/gql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_parseClientMessage(t *testing.T) {
	tests := []struct {
		name          string
		protocol      string
		raw           string
		wantOperation bool
		wantErr       error
	}{
		{name: "subscribe carries an operation", protocol: protocolTransportWS, raw: `{"id":"1","type":"subscribe","payload":{"query":"{ a }"}}`, wantOperation: true},
		{name: "start carries an operation", protocol: protocolLegacyWS, raw: `{"id":"1","type":"start","payload":{"query":"{ a }"}}`, wantOperation: true},
		{name: "connection_init has no operation", protocol: protocolTransportWS, raw: `{"type":"connection_init","payload":{"headers":{}}}`},
		{name: "start does not exist in the current protocol", protocol: protocolTransportWS, raw: `{"id":"1","type":"start","payload":{"query":"{ a }"}}`, wantErr: errInvalidMessage},
		{name: "subscribe does not exist in the legacy protocol", protocol: protocolLegacyWS, raw: `{"id":"1","type":"subscribe","payload":{"query":"{ a }"}}`, wantErr: errInvalidMessage},
		{name: "type is case sensitive", protocol: protocolTransportWS, raw: `{"id":"1","Type":"subscribe","payload":{"query":"{ a }"}}`, wantErr: errInvalidMessage},
		{name: "batches are refused", protocol: protocolTransportWS, raw: `[{"id":"1","type":"subscribe","payload":{"query":"{ a }"}}]`, wantErr: errInvalidMessage},
		{name: "batched payloads are refused", protocol: protocolTransportWS, raw: `{"id":"1","type":"subscribe","payload":[{"query":"{ a }"}]}`, wantErr: errInvalidMessage},
		{name: "query must be a string", protocol: protocolTransportWS, raw: `{"id":"1","type":"subscribe","payload":{"query":1}}`, wantErr: errInvalidMessage},
		{name: "id is required", protocol: protocolTransportWS, raw: `{"type":"subscribe","payload":{"query":"{ a }"}}`, wantErr: errMissingID},
		{name: "not json", protocol: protocolTransportWS, raw: `nope`, wantErr: errInvalidMessage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, op, err := parseClientMessage(tt.protocol, []byte(tt.raw))
			assert.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, tt.wantOperation, op != nil)
		})
	}
}

func Test_operation_encode(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		swap    func(data gql.RequestData) gql.RequestData
		want    string
	}{
		{
			name:    "keeps variables exactly as they were sent",
			payload: `{"query":"q","operationName":"A","variables":{"id":9007199254740993},"extensions":{"trace":{"a":1}}}`,
			want:    `{"query":"q","operationName":"A","variables":{"id":9007199254740993},"extensions":{"trace":{"a":1}}}`,
		},
		{
			name:    "drops keys another parser could mistake for the validated ones",
			payload: `{"query":"validated","Query":"smuggled","QUERY":"smuggled","unknown":1}`,
			want:    `{"query":"validated"}`,
		},
		{
			name:    "duplicate keys collapse into the validated one",
			payload: `{"query":"smuggled","query":"validated"}`,
			want:    `{"query":"validated"}`,
		},
		{
			name:    "sends the swapped trusted document without its hash",
			payload: `{"extensions":{"persistedQuery":{"sha256Hash":"abc"}}}`,
			swap: func(data gql.RequestData) gql.RequestData {
				assert.Equal(t, "abc", data.Extensions.PersistedQuery.Sha256Hash)
				return gql.RequestData{Query: "trusted", OperationName: "Trusted"}
			},
			want: `{"query":"trusted","operationName":"Trusted"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op, err := parseOperation([]byte(tt.payload))
			require.NoError(t, err)

			data := op.data
			if tt.swap != nil {
				data = tt.swap(data)
			}
			got, err := op.encode(data)
			require.NoError(t, err)
			// compared as text, JSONEq loses the precision of large numbers
			if tt.name == "keeps variables exactly as they were sent" {
				assert.Contains(t, string(got), "9007199254740993")
			}
			assert.JSONEq(t, tt.want, string(got))
		})
	}
}
