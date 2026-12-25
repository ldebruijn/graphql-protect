// Package websocket proxies GraphQL over WebSocket, validating every operation sent over a connection.
package websocket

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/ldebruijn/graphql-protect/internal/business/gql"
	"github.com/ldebruijn/graphql-protect/internal/business/rules/block_field_suggestions"
	"github.com/ldebruijn/graphql-protect/internal/business/rules/obfuscate_upstream_errors"
	"github.com/ldebruijn/graphql-protect/internal/http/proxy"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

var (
	activeConnections = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: "graphql_protect",
		Subsystem: "websocket",
		Name:      "active_connections",
		Help:      "The current number of proxied WebSocket connections",
	})
	operationCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "graphql_protect",
		Subsystem: "websocket",
		Name:      "operations_count",
		Help:      "The results of validating operations received over WebSocket connections",
	},
		[]string{"result"},
	)
)

func init() {
	prometheus.MustRegister(activeConnections, operationCounter)
}

type Config struct {
	Enabled bool `yaml:"enabled"`
}

func DefaultConfig() Config {
	return Config{
		Enabled: false,
	}
}

// ValidateFunc validates an operation, and returns the operation that should be sent to the upstream.
type ValidateFunc func(ctx context.Context, data gql.RequestData, headers http.Header) (gql.RequestData, gqlerror.List)

type Options struct {
	Target proxy.Config
	// MaxMessageBytes limits the size of client messages, 0 disables the limit
	MaxMessageBytes int
	// WriteTimeout limits how long sending a single message may take, 0 disables the limit
	WriteTimeout            time.Duration
	BlockFieldSuggestions   *block_field_suggestions.BlockFieldSuggestionsHandler
	ObfuscateUpstreamErrors *obfuscate_upstream_errors.ObfuscateUpstreamErrors
	LogGraphqlErrors        bool
	Validate                ValidateFunc
}

type Handler struct {
	log       *slog.Logger
	opts      Options
	target    *url.URL
	client    *http.Client
	responses *responseProcessor

	shutdownCtx context.Context
	shutdown    context.CancelFunc
	lock        sync.Mutex
	sessions    sync.WaitGroup
}

func NewHandler(log *slog.Logger, opts Options) (*Handler, error) {
	target, err := url.Parse(opts.Target.Host)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &Handler{
		log:    log,
		opts:   opts,
		target: target,
		client: &http.Client{
			Transport: proxy.NewTransport(opts.Target),
			Timeout:   opts.Target.Timeout, // only applies to the handshake
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		responses: &responseProcessor{
			log:                     log,
			blockFieldSuggestions:   opts.BlockFieldSuggestions,
			obfuscateUpstreamErrors: opts.ObfuscateUpstreamErrors,
			logGraphqlErrors:        opts.LogGraphqlErrors,
		},
		shutdownCtx: ctx,
		shutdown:    cancel,
	}, nil
}

// IsUpgrade tells whether the request asks to switch to the WebSocket protocol.
func IsUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	protocols := supportedProtocols(r)
	if len(protocols) == 0 {
		writeError(w, http.StatusBadRequest, "unsupported websocket subprotocol, use graphql-transport-ws or graphql-ws")
		return
	}

	if !h.register() {
		writeError(w, http.StatusServiceUnavailable, "shutting down")
		return
	}
	defer h.sessions.Done()

	// The upstream is connected first, so it decides on the handshake just like it does without protect in between.
	upstream, status := h.dial(r, protocols)
	if upstream == nil {
		writeError(w, status, "websocket connection refused by upstream")
		return
	}
	defer upstream.CloseNow() // nolint:errcheck

	client, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{upstream.Subprotocol()},
		// The upstream received the Origin header, and has accepted it
		InsecureSkipVerify: true,
	})
	if err != nil {
		h.log.Warn("Could not accept websocket connection", "err", err)
		return
	}
	defer client.CloseNow() // nolint:errcheck

	client.SetReadLimit(readLimit(h.opts.MaxMessageBytes))
	upstream.SetReadLimit(-1)

	activeConnections.Inc()
	defer activeConnections.Dec()

	s := &session{handler: h, client: client, upstream: upstream, headers: r.Header}
	s.run(r.Context())
}

// Shutdown closes all connections, and waits for them to finish.
func (h *Handler) Shutdown(ctx context.Context) error {
	h.lock.Lock()
	h.shutdown()
	h.lock.Unlock()

	done := make(chan struct{})
	go func() {
		h.sessions.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Handler) register() bool {
	h.lock.Lock()
	defer h.lock.Unlock()

	if h.shutdownCtx.Err() != nil {
		return false
	}
	h.sessions.Add(1)
	return true
}

// dial connects to the upstream, or returns the HTTP status to answer the client with.
func (h *Handler) dial(r *http.Request, protocols []string) (*websocket.Conn, int) {
	out := r.Clone(r.Context())
	removeHandshakeHeaders(out.Header)

	// same rewrite as the HTTP proxy
	req := &httputil.ProxyRequest{In: r, Out: out}
	req.SetXForwarded()
	req.SetURL(h.target)

	conn, res, err := websocket.Dial(r.Context(), out.URL.String(), &websocket.DialOptions{ // nolint:bodyclose // closed by the library
		HTTPClient:   h.client,
		HTTPHeader:   out.Header,
		Host:         r.Host,
		Subprotocols: protocols,
	})
	if err != nil {
		h.log.Warn("Could not open websocket connection to upstream", "err", err)
		if res != nil && res.StatusCode >= http.StatusBadRequest {
			return nil, res.StatusCode
		}
		return nil, http.StatusBadGateway
	}

	if _, ok := clientMessageTypes[conn.Subprotocol()]; !ok {
		h.log.Warn("Upstream did not select a supported websocket subprotocol", "subprotocol", conn.Subprotocol())
		_ = conn.CloseNow()
		return nil, http.StatusBadGateway
	}
	return conn, 0
}

type closeReason struct {
	code   websocket.StatusCode
	reason string
}

var (
	goingAway    = closeReason{code: websocket.StatusGoingAway}
	upstreamLost = closeReason{code: websocket.StatusBadGateway, reason: "upstream connection lost"}
)

type session struct {
	handler   *Handler
	client    *websocket.Conn
	upstream  *websocket.Conn
	headers   http.Header
	closeOnce sync.Once
}

func (s *session) run(ctx context.Context) {
	done := make(chan struct{})
	defer func() {
		_ = s.client.CloseNow()
		_ = s.upstream.CloseNow()
		<-done
	}()

	go func() {
		defer close(done)
		s.close(s.forwardUpstream(ctx))
	}()

	stop := context.AfterFunc(s.handler.shutdownCtx, func() {
		s.close(goingAway, goingAway)
	})
	defer stop()

	// Runs on the goroutine of the request, so the recover middleware also covers validation of operations
	s.close(s.forwardClient(ctx))
}

// close performs the closing handshake with both sides, only the first call decides on the reasons.
func (s *session) close(client, upstream closeReason) {
	s.closeOnce.Do(func() {
		var wg sync.WaitGroup
		wg.Go(func() { _ = s.client.Close(client.code, client.reason) })
		wg.Go(func() { _ = s.upstream.Close(upstream.code, upstream.reason) })
		wg.Wait()
	})
}

// forwardClient sends validated client messages to the upstream.
// It returns the reasons to close the client and the upstream connection with.
func (s *session) forwardClient(ctx context.Context) (closeReason, closeReason) {
	for {
		kind, raw, err := s.client.Read(ctx)
		if err != nil {
			return goingAway, closeReasonFrom(err, goingAway)
		}
		if kind != websocket.MessageText {
			return invalid(errUnsupportedFrame), goingAway
		}

		msg, op, err := parseClientMessage(s.client.Subprotocol(), raw)
		if err != nil {
			return invalid(err), goingAway
		}

		if op != nil {
			errs := s.validate(ctx, &msg, op)
			if len(errs) > 0 {
				if err := s.reject(ctx, msg, errs); err != nil {
					return goingAway, goingAway
				}
				continue
			}
		}

		bts, err := json.Marshal(msg)
		if err != nil {
			return invalid(errInvalidMessage), goingAway
		}
		if err := s.write(ctx, s.upstream, bts); err != nil {
			return upstreamLost, goingAway
		}
	}
}

// validate runs the protections, and replaces the payload of the message with the validated operation.
func (s *session) validate(ctx context.Context, msg *message, op *operation) gqlerror.List {
	data, errs := s.handler.opts.Validate(ctx, op.data, s.headers)
	if len(errs) == 0 && data.Query == "" {
		errs = gqlerror.List{gqlerror.Wrap(errMissingQuery)}
	}
	if len(errs) > 0 {
		operationCounter.WithLabelValues("rejected").Inc()
		return errs
	}

	payload, err := op.encode(data)
	if err != nil {
		operationCounter.WithLabelValues("rejected").Inc()
		return gqlerror.List{gqlerror.Wrap(errInvalidMessage)}
	}

	operationCounter.WithLabelValues("allowed").Inc()
	msg.Payload = payload
	return nil
}

func (s *session) reject(ctx context.Context, msg message, errs gqlerror.List) error {
	bts, err := errorMessage(s.client.Subprotocol(), msg.ID, errs)
	if err != nil {
		return err
	}
	return s.write(ctx, s.client, bts)
}

// forwardUpstream sends upstream messages to the client.
// It returns the reasons to close the client and the upstream connection with.
func (s *session) forwardUpstream(ctx context.Context) (closeReason, closeReason) {
	for {
		_, raw, err := s.upstream.Read(ctx)
		if err != nil {
			reason := closeReasonFrom(err, upstreamLost)
			if s.handler.opts.ObfuscateUpstreamErrors.Enabled() {
				reason.reason = ""
			}
			return reason, goingAway
		}

		bts, err := s.handler.responses.process(raw)
		if err != nil {
			s.handler.log.Warn("Received invalid websocket message from upstream", "err", err)
			return upstreamLost, goingAway
		}
		if err := s.write(ctx, s.client, bts); err != nil {
			return goingAway, goingAway
		}
	}
}

func (s *session) write(ctx context.Context, conn *websocket.Conn, bts []byte) error {
	if s.handler.opts.WriteTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.handler.opts.WriteTimeout)
		defer cancel()
	}
	return conn.Write(ctx, websocket.MessageText, bts)
}

// closeReasonFrom returns the reason the other side closed with, or the fallback if the connection was lost.
func closeReasonFrom(err error, fallback closeReason) closeReason {
	if closed, ok := errors.AsType[websocket.CloseError](err); ok {
		return closeReason{code: closed.Code, reason: closed.Reason}
	}
	return fallback
}

func invalid(err error) closeReason {
	return closeReason{code: 4400, reason: err.Error()}
}

func supportedProtocols(r *http.Request) []string {
	var protocols []string
	for _, header := range r.Header.Values("Sec-WebSocket-Protocol") {
		for protocol := range strings.SplitSeq(header, ",") {
			protocol = strings.TrimSpace(protocol)
			if _, ok := clientMessageTypes[protocol]; ok {
				protocols = append(protocols, protocol)
			}
		}
	}
	return protocols
}

// removeHandshakeHeaders removes hop-by-hop headers, and the ones the library sets for the upstream connection.
func removeHandshakeHeaders(header http.Header) {
	forwardedFor := header["X-Forwarded-For"]
	for _, value := range header.Values("Connection") {
		for name := range strings.SplitSeq(value, ",") {
			header.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{
		"Connection", "Upgrade", "Keep-Alive", "Proxy-Connection", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding",
		"Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Protocol", "Sec-Websocket-Extensions",
	} {
		header.Del(name)
	}
	if forwardedFor != nil {
		header["X-Forwarded-For"] = forwardedFor
	}
}

func readLimit(maxBytes int) int64 {
	if maxBytes <= 0 {
		return -1
	}
	return int64(maxBytes)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": gqlerror.List{{Message: msg}}})
}
