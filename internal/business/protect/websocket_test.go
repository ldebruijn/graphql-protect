package protect

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/ldebruijn/graphql-protect/internal/app/config"
	"github.com/ldebruijn/graphql-protect/internal/business/schema"
	"github.com/ldebruijn/graphql-protect/internal/business/trusteddocuments"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const transportWS = "graphql-transport-ws"

// wsUpstream is a GraphQL server that records what it receives, and lets the test decide what to send.
type wsUpstream struct {
	server    *httptest.Server
	handshake chan http.Header
	received  chan string
	send      chan string
	closed    chan error
}

func newWSUpstream(t *testing.T) *wsUpstream {
	t.Helper()
	u := &wsUpstream{
		handshake: make(chan http.Header, 1),
		received:  make(chan string, 10),
		send:      make(chan string, 10),
		closed:    make(chan error, 1),
	}
	u.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "invalid" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		u.handshake <- r.Header.Clone()
		// verifies the origin, as protect leaves that to the upstream
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{transportWS, "graphql-ws"}})
		if err != nil {
			return
		}
		defer conn.CloseNow() // nolint:errcheck

		go func() {
			for msg := range u.send {
				if msg == "close" {
					_ = conn.Close(4403, "Forbidden")
					return
				}
				_ = conn.Write(context.Background(), websocket.MessageText, []byte(msg))
			}
		}()
		for {
			_, msg, err := conn.Read(context.Background())
			if err != nil {
				u.closed <- err
				return
			}
			u.received <- string(msg)
		}
	}))
	t.Cleanup(func() {
		close(u.send)
		u.server.Close()
	})
	return u
}

func newWSProtect(t *testing.T, upstream *wsUpstream, override func(cfg *config.Config)) (*GraphQLProtect, string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "schema.graphql"), []byte(`
type Query { hello: String }
type Subscription { ticks: Int, node: Node }
type Node { id: ID, child: Node }`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "operations.json"), []byte(`{"known":"subscription Ticks { ticks }"}`), 0600))

	cfg, err := config.NewConfig(filepath.Join(dir, "missing.yml"))
	require.ErrorIs(t, err, config.ErrConfigFileNotFound)
	cfg.WebSocket.Enabled = true
	cfg.Target.Host = upstream.server.URL
	cfg.Schema.Path = filepath.Join(dir, "schema.graphql")
	cfg.Schema.AutoReload.Enabled = false
	cfg.PersistedOperations.Loader.Location = dir
	cfg.PersistedOperations.Loader.Reload.Enabled = false
	cfg.ObfuscateUpstreamErrors = false
	if override != nil {
		override(cfg)
	}

	log := slog.Default()
	loader, err := trusteddocuments.NewLoaderFromConfig(cfg.PersistedOperations, log)
	require.NoError(t, err)
	po, err := trusteddocuments.NewPersistedOperations(log, cfg.PersistedOperations, loader)
	require.NoError(t, err)
	schemaProvider, err := schema.NewSchema(cfg.Schema, log)
	require.NoError(t, err)
	p, err := NewGraphQLProtect(log, cfg, po, schemaProvider, &noop{})
	require.NoError(t, err)

	server := httptest.NewUnstartedServer(p)
	server.Config.ReadTimeout = 100 * time.Millisecond
	server.Config.WriteTimeout = 100 * time.Millisecond
	server.Start()
	t.Cleanup(server.Close)
	return p, server.URL + "/graphql"
}

func dialWS(t *testing.T, url string, protocol string, header http.Header) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{Subprotocols: []string{protocol}, HTTPHeader: header}) // nolint:bodyclose
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func writeWS(t *testing.T, conn *websocket.Conn, msg string) {
	t.Helper()
	require.NoError(t, conn.Write(t.Context(), websocket.MessageText, []byte(msg)))
}

func readWS(t *testing.T, conn *websocket.Conn) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, msg, err := conn.Read(ctx)
	return string(msg), err
}

func receive[T any](t *testing.T, ch chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the upstream")
		panic("unreachable")
	}
}

func TestWebSocket_ProxiesSubscription(t *testing.T) {
	for protocol, types := range map[string][2]string{transportWS: {"subscribe", "next"}, "graphql-ws": {"start", "data"}} {
		t.Run(protocol, func(t *testing.T) {
			upstream := newWSUpstream(t)
			_, url := newWSProtect(t, upstream, nil)
			conn := dialWS(t, url, protocol, http.Header{"Authorization": {"token"}, "X-Forwarded-For": {"1.2.3.4"}})

			assert.Equal(t, protocol, conn.Subprotocol())
			handshake := receive(t, upstream.handshake)
			assert.Equal(t, "token", handshake.Get("Authorization"))
			assert.Equal(t, "1.2.3.4, 127.0.0.1", handshake.Get("X-Forwarded-For"))

			writeWS(t, conn, `{"type":"connection_init","payload":{"headers":{"a":"b"}}}`)
			assert.JSONEq(t, `{"type":"connection_init","payload":{"headers":{"a":"b"}}}`, receive(t, upstream.received))

			subscribe := `{"id":"1","type":"` + types[0] + `","payload":{"query":"subscription { ticks }"}}`
			writeWS(t, conn, subscribe)
			assert.JSONEq(t, subscribe, receive(t, upstream.received))

			// outlives the read and write timeout of the HTTP server
			time.Sleep(300 * time.Millisecond)

			next := `{"id":"1","type":"` + types[1] + `","payload":{"data":{"ticks":1}}}`
			upstream.send <- next
			got, err := readWS(t, conn)
			require.NoError(t, err)
			assert.Equal(t, next, got)
		})
	}
}

func TestWebSocket_RejectsInvalidOperations(t *testing.T) {
	tests := []struct {
		name     string
		payload  string
		override func(cfg *config.Config)
		want     string
	}{
		{name: "schema", payload: `{"query":"subscription { unknown }"}`, want: "Cannot query field"},
		{name: "syntax", payload: `{"query":"subscription {"}`, want: "Expected Name"},
		{name: "empty", payload: `{}`, want: "requires a query"},
		{name: "max depth", payload: `{"query":"subscription { node { child { child { id } } } }"}`, override: func(cfg *config.Config) { cfg.MaxDepth.Field.Max = 2 }, want: "depth"},
		{name: "max aliases", payload: `{"query":"query { a: hello b: hello }"}`, override: func(cfg *config.Config) { cfg.MaxAliases.Max = 1 }, want: "aliases"},
		{name: "max tokens", payload: `{"query":"query { hello }"}`, override: func(cfg *config.Config) { cfg.MaxTokens.Max = 2 }, want: "tokens"},
		{name: "trusted documents", payload: `{"query":"subscription { ticks }"}`, override: func(cfg *config.Config) { cfg.PersistedOperations.Enabled = true }, want: "PersistedQueryNotFound"},
		{name: "obfuscated", payload: `{"query":"subscription { unknown }"}`, override: func(cfg *config.Config) { cfg.ObfuscateValidationErrors = true }, want: `[{"message":"error(s) redacted"}]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := newWSUpstream(t)
			_, url := newWSProtect(t, upstream, tt.override)
			conn := dialWS(t, url, transportWS, nil)

			writeWS(t, conn, `{"id":"1","type":"subscribe","payload":`+tt.payload+`}`)
			got, err := readWS(t, conn)
			require.NoError(t, err)
			assert.True(t, strings.HasPrefix(got, `{"id":"1","type":"error","payload":[`), got)
			assert.Contains(t, got, tt.want)

			// the connection stays usable, and the first thing the upstream sees is the message after it
			writeWS(t, conn, `{"type":"ping"}`)
			assert.JSONEq(t, `{"type":"ping"}`, receive(t, upstream.received))
		})
	}
}

func TestWebSocket_ForwardsOnlyWhatIsValidated(t *testing.T) {
	upstream := newWSUpstream(t)
	_, url := newWSProtect(t, upstream, nil)
	conn := dialWS(t, url, transportWS, nil)

	writeWS(t, conn, `{"id":"1","type":"subscribe","payload":{"query":"{ evil }","query":"{ hello }","Query":"{ evil }"}}`)
	assert.JSONEq(t, `{"id":"1","type":"subscribe","payload":{"query":"{ hello }"}}`, receive(t, upstream.received))
}

func TestWebSocket_SwapsTrustedDocuments(t *testing.T) {
	upstream := newWSUpstream(t)
	_, url := newWSProtect(t, upstream, func(cfg *config.Config) { cfg.PersistedOperations.Enabled = true })
	conn := dialWS(t, url, transportWS, nil)

	writeWS(t, conn, `{"id":"1","type":"subscribe","payload":{"extensions":{"persistedQuery":{"sha256Hash":"known"}}}}`)
	assert.JSONEq(t, `{"id":"1","type":"subscribe","payload":{"query":"subscription Ticks { ticks }","operationName":"Ticks"}}`, receive(t, upstream.received))
}

func TestWebSocket_Closing(t *testing.T) {
	t.Run("invalid message closes the connection", func(t *testing.T) {
		upstream := newWSUpstream(t)
		_, url := newWSProtect(t, upstream, nil)
		conn := dialWS(t, url, transportWS, nil)

		writeWS(t, conn, `{"id":"1","type":"start","payload":{"query":"{ hello }"}}`)
		_, err := readWS(t, conn)
		assert.EqualValues(t, 4400, websocket.CloseStatus(err))
		assert.Equal(t, websocket.StatusGoingAway, websocket.CloseStatus(receive(t, upstream.closed)))
		assert.Empty(t, upstream.received)
	})
	t.Run("too large message closes the connection", func(t *testing.T) {
		upstream := newWSUpstream(t)
		_, url := newWSProtect(t, upstream, func(cfg *config.Config) { cfg.Web.RequestBodyMaxBytes = 100 })
		conn := dialWS(t, url, transportWS, nil)

		writeWS(t, conn, `{"type":"ping","payload":"`+strings.Repeat("a", 200)+`"}`)
		_, err := readWS(t, conn)
		assert.Equal(t, websocket.StatusMessageTooBig, websocket.CloseStatus(err))
		assert.Empty(t, upstream.received)
	})
	t.Run("client close reaches the upstream", func(t *testing.T) {
		upstream := newWSUpstream(t)
		_, url := newWSProtect(t, upstream, nil)
		conn := dialWS(t, url, transportWS, nil)

		require.NoError(t, conn.Close(websocket.StatusNormalClosure, "done"))
		assert.Equal(t, websocket.StatusNormalClosure, websocket.CloseStatus(receive(t, upstream.closed)))
	})
	t.Run("upstream close reaches the client", func(t *testing.T) {
		upstream := newWSUpstream(t)
		_, url := newWSProtect(t, upstream, nil)
		conn := dialWS(t, url, transportWS, nil)

		upstream.send <- "close"
		_, err := readWS(t, conn)
		assert.EqualValues(t, 4403, websocket.CloseStatus(err))
		assert.ErrorContains(t, err, "Forbidden")
	})
	t.Run("shutdown closes both sides, and refuses new connections", func(t *testing.T) {
		upstream := newWSUpstream(t)
		p, url := newWSProtect(t, upstream, nil)
		conn := dialWS(t, url, transportWS, nil)

		done := make(chan error, 1)
		go func() { done <- p.ShutdownWebSockets(t.Context()) }()
		_, err := readWS(t, conn)
		assert.Equal(t, websocket.StatusGoingAway, websocket.CloseStatus(err))
		assert.NoError(t, receive(t, done))

		_, res, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{Subprotocols: []string{transportWS}}) // nolint:bodyclose
		assert.Error(t, err)
		assert.Equal(t, http.StatusServiceUnavailable, res.StatusCode)
	})
}

func TestWebSocket_RefusesHandshake(t *testing.T) {
	tests := []struct {
		name     string
		protocol string
		query    string
		header   http.Header
		want     int
	}{
		{name: "unsupported subprotocol", protocol: "other", want: http.StatusBadRequest},
		{name: "operation in the URL", protocol: transportWS, query: "?query={hello}", want: http.StatusMethodNotAllowed},
		{name: "status of the upstream", protocol: transportWS, header: http.Header{"Authorization": {"invalid"}}, want: http.StatusUnauthorized},
		{name: "origin the upstream does not accept", protocol: transportWS, header: http.Header{"Origin": {"https://evil.example"}}, want: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, url := newWSProtect(t, newWSUpstream(t), nil)
			_, res, err := websocket.Dial(t.Context(), url+tt.query, &websocket.DialOptions{Subprotocols: []string{tt.protocol}, HTTPHeader: tt.header}) // nolint:bodyclose
			assert.Error(t, err)
			require.NotNil(t, res)
			assert.Equal(t, tt.want, res.StatusCode)
		})
	}
}
