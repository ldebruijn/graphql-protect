package protect

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"fmt"
	"log/slog"
	"net/http"

	"github.com/ldebruijn/graphql-protect/internal/app/config"
	"github.com/ldebruijn/graphql-protect/internal/business/gql"
	"github.com/ldebruijn/graphql-protect/internal/business/rules/accesslogging"
	"github.com/ldebruijn/graphql-protect/internal/business/rules/aliases"
	"github.com/ldebruijn/graphql-protect/internal/business/rules/batch"
	"github.com/ldebruijn/graphql-protect/internal/business/rules/block_field_suggestions"
	"github.com/ldebruijn/graphql-protect/internal/business/rules/enforce_post"
	"github.com/ldebruijn/graphql-protect/internal/business/rules/max_depth"
	"github.com/ldebruijn/graphql-protect/internal/business/rules/obfuscate_upstream_errors"
	"github.com/ldebruijn/graphql-protect/internal/business/rules/tokens"
	"github.com/ldebruijn/graphql-protect/internal/business/schema"
	"github.com/ldebruijn/graphql-protect/internal/business/trusteddocuments"
	"github.com/ldebruijn/graphql-protect/internal/business/validation"
	"github.com/ldebruijn/graphql-protect/internal/http/websocket"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"github.com/vektah/gqlparser/v2/parser"
	"github.com/vektah/gqlparser/v2/validator"
	validatorrules "github.com/vektah/gqlparser/v2/validator/rules"
	"go.opentelemetry.io/otel"
)

var (
	ErrRedacted = errors.New("error(s) redacted")

	tracer = otel.Tracer("github.com/ldebruijn/graphql-protect/internal/business/protect")
)

type GraphQLProtect struct {
	log            *slog.Logger
	cfg            *config.Config
	schema         *schema.Provider
	tokens         *tokens.MaxTokensRule
	maxBatch       *batch.MaxBatchRule
	accessLogging  *accesslogging.AccessLogging
	next           http.Handler
	preFilterChain func(handler http.Handler) http.Handler
	rules          *validatorrules.Rules
	trustedDocs    *trusteddocuments.Handler
	websocket      *websocket.Handler // nil when disabled
}

func NewGraphQLProtect(log *slog.Logger, cfg *config.Config, po *trusteddocuments.Handler, schema *schema.Provider, upstreamHandler http.Handler) (*GraphQLProtect, error) {
	rules := validatorrules.NewDefaultRules()

	if cfg.BlockFieldSuggestions.Enabled {
		rules.ReplaceRule("FieldsOnCorrectType", validatorrules.FieldsOnCorrectTypeRuleWithoutSuggestions.RuleFunc)
	}

	aliases.NewMaxAliasesRule(cfg.MaxAliases, rules)
	max_depth.NewMaxDepthRule(cfg.MaxDepth, rules)
	maxBatch, err := batch.NewMaxBatch(cfg.MaxBatch)
	if err != nil {
		log.Warn("Error initializing maximum batch protection", "err", err)
	}

	accessLogging, err := accesslogging.NewAccessLogging(cfg.AccessLogging, log)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize access logging: %w", err)
	}

	enforcePostMethod := enforce_post.EnforcePostMethod(cfg.EnforcePost)

	protect := &GraphQLProtect{
		log:           log,
		cfg:           cfg,
		schema:        schema,
		tokens:        tokens.MaxTokens(cfg.MaxTokens),
		maxBatch:      maxBatch,
		accessLogging: accessLogging,
		preFilterChain: func(next http.Handler) http.Handler {
			return enforcePostMethod(po.SwapHashForQuery(next))
		},
		next:        upstreamHandler,
		rules:       rules,
		trustedDocs: po,
	}

	if cfg.WebSocket.Enabled {
		protect.websocket, err = protect.newWebSocketHandler()
		if err != nil {
			return nil, fmt.Errorf("failed to initialize websocket support: %w", err)
		}
	}

	return protect, nil
}

func (p *GraphQLProtect) newWebSocketHandler() (*websocket.Handler, error) {
	return websocket.NewHandler(p.log, websocket.Options{
		Target:                  p.cfg.Target,
		MaxMessageBytes:         p.cfg.Web.RequestBodyMaxBytes,
		WriteTimeout:            p.cfg.Web.WriteTimeout,
		BlockFieldSuggestions:   block_field_suggestions.NewBlockFieldSuggestionsHandler(p.cfg.BlockFieldSuggestions),
		ObfuscateUpstreamErrors: obfuscate_upstream_errors.NewObfuscateUpstreamErrors(p.cfg.ObfuscateUpstreamErrors),
		LogGraphqlErrors:        p.cfg.LogGraphqlErrors,
		Validate:                p.validateWebSocketOperation,
	})
}

func (p *GraphQLProtect) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if websocket.IsUpgrade(r) {
		if p.websocket != nil {
			p.serveWebSocket(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":[{"message":"websocket connections are not supported"}]}`))
		return
	}

	ctx := r.Context()

	// Create timing context if not already present (middleware normally provides this)
	if TimingContextFromContext(ctx) == nil {
		tc := NewTimingContext()
		ctx = WithTimingContext(ctx, tc)
	}

	ctx, span := tracer.Start(ctx, "Handle Request")
	defer span.End()
	p.preFilterChain(http.HandlerFunc(p.handle)).ServeHTTP(w, r.WithContext(ctx))
}

func (p *GraphQLProtect) serveWebSocket(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "405 - method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// the lifetime of a connection says nothing about request latency
	if tc := TimingContextFromContext(r.Context()); tc != nil {
		tc.LongLived = true
	}

	// the filters still apply to operations in the URL of the handshake
	p.preFilterChain(p.websocket).ServeHTTP(w, r)
}

// validateWebSocketOperation applies the same protections to an operation as an HTTP request gets.
func (p *GraphQLProtect) validateWebSocketOperation(ctx context.Context, data gql.RequestData, headers http.Header) (gql.RequestData, gqlerror.List) {
	ctx, span := tracer.Start(ctx, "Validate WebSocket Operation")
	defer span.End()

	data, err := p.trustedDocs.Resolve(data)
	if err != nil {
		return data, gqlerror.List{gqlerror.Wrap(err)}
	}

	errs := filterRejected(p.ValidateQuery(ctx, data))
	p.accessLogging.Log([]gql.RequestData{data}, headers)

	if len(errs) > 0 && p.cfg.ObfuscateValidationErrors {
		errs = gqlerror.List{gqlerror.Wrap(ErrRedacted)}
	}
	return data, errs
}

func (p *GraphQLProtect) handle(w http.ResponseWriter, r *http.Request) {
	ctx, span := tracer.Start(r.Context(), "Setup Request Body Limit")
	if p.cfg.Web.RequestBodyMaxBytes != 0 {
		r.Body = http.MaxBytesReader(w, r.Body, int64(p.cfg.Web.RequestBodyMaxBytes))
	}
	span.End()

	payloads, validationErrors := p.validateRequest(r)

	ctx, span = tracer.Start(ctx, "Access Logging")
	p.accessLogging.Log(payloads, r.Header)
	span.End()

	if len(validationErrors) > 0 {
		_, span := tracer.Start(ctx, "Handle Validation Errors")
		if p.cfg.ObfuscateValidationErrors {
			validationErrors = gqlerror.List{gqlerror.Wrap(ErrRedacted)}
		}

		response := map[string]interface{}{
			"data":   nil,
			"errors": validationErrors,
		}

		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(response)
		if err != nil {
			p.log.Error("could not encode error", "err", err)
		}
		span.End()
		return
	}

	tc := TimingContextFromContext(ctx)
	if tc != nil {
		tc.MarkEnd()
	}

	ctx, span = tracer.Start(ctx, "Proxy to Upstream")
	p.next.ServeHTTP(w, r.WithContext(ctx))
	span.End()
}

func (p *GraphQLProtect) validateRequest(r *http.Request) ([]gql.RequestData, gqlerror.List) {
	tc := TimingContextFromContext(r.Context())

	payload, err := p.parseAndTimeRequest(r.Context(), r, tc)
	if err != nil {
		return nil, gqlerror.List{gqlerror.Wrap(err)}
	}

	var errs gqlerror.List

	err = p.validateBatchAndTime(r.Context(), payload, tc)
	if err != nil {
		errs = append(errs, gqlerror.Wrap(err))
		return nil, errs
	}

	errs = p.validateQueriesAndTime(r.Context(), payload, tc)

	_, span := tracer.Start(r.Context(), "Filter Rejected Errors")
	filtered := filterRejected(errs)
	span.End()

	return payload, filtered
}

func (p *GraphQLProtect) parseAndTimeRequest(ctx context.Context, r *http.Request, tc *TimingContext) ([]gql.RequestData, error) {
	_, span := tracer.Start(ctx, "Parse Request Payload")
	start := time.Now()
	payload, err := gql.ParseRequestPayload(r)
	span.End()

	if tc != nil {
		duration := time.Since(start)
		tc.RecordPhase("parse_request", duration)
		RecordValidationDuration("parse_request", resultFromError(err), duration)
	}
	return payload, err
}

func (p *GraphQLProtect) validateBatchAndTime(ctx context.Context, payload []gql.RequestData, tc *TimingContext) error {
	_, span := tracer.Start(ctx, "Validate Batch Limits")
	start := time.Now()
	err := p.maxBatch.Validate(payload)
	span.End()

	if tc != nil {
		duration := time.Since(start)
		tc.RecordPhase("batch_check", duration)
		RecordValidationDuration("batch_check", resultFromError(err), duration)
	}
	return err
}

func (p *GraphQLProtect) validateQueriesAndTime(ctx context.Context, payload []gql.RequestData, tc *TimingContext) gqlerror.List {
	_, span := tracer.Start(ctx, "Validate Individual Queries")
	start := time.Now()

	var errs gqlerror.List
	for _, data := range payload {
		_, querySpan := tracer.Start(ctx, "Validate Query")
		validationErrors := p.ValidateQuery(ctx, data)
		if len(validationErrors) > 0 {
			errs = append(errs, validationErrors...)
		}
		querySpan.End()
	}

	duration := time.Since(start)
	span.End()

	if tc != nil {
		tc.RecordPhase("validation", duration)
		RecordValidationDuration("validation", resultFromErrors(errs), duration)
	}

	return errs
}

func filterRejected(errs gqlerror.List) gqlerror.List {
	var filtered gqlerror.List
	for _, err := range errs {
		if ruleResult, ok := errors.AsType[validation.RuleValidationResult](err); ok {
			if ruleResult.Result == validation.REJECTED {
				filtered = append(filtered, err)
			}
			continue
		}
		// if error is not a validation error, it should be returned
		filtered = append(filtered, err)
	}

	return filtered
}

func (p *GraphQLProtect) ValidateQuery(ctx context.Context, data gql.RequestData) gqlerror.List {
	tc := TimingContextFromContext(ctx)

	ctx, span := tracer.Start(ctx, "Create Operation Source")
	operationSource := &ast.Source{
		Input: data.Query,
	}
	span.End()

	ctx, span = tracer.Start(ctx, "Validate Token Limits")
	start := time.Now()
	err := p.tokens.Validate(operationSource, data.OperationName)
	duration := time.Since(start)
	span.End()
	if tc != nil {
		RecordValidationDuration("tokens", resultFromError(err), duration)
	}
	if err != nil {
		return gqlerror.List{gqlerror.Wrap(err)}
	}

	ctx, span = tracer.Start(ctx, "Parse GraphQL Query")
	start = time.Now()
	query, err := parser.ParseQuery(operationSource)
	duration = time.Since(start)
	span.End()
	if tc != nil {
		RecordValidationDuration("parse_gql", resultFromError(err), duration)
	}
	if err != nil {
		return gqlerror.List{gqlerror.Wrap(err)}
	}

	_, span = tracer.Start(ctx, "Validate with Protection Rules")
	start = time.Now()
	result := validator.ValidateWithRules(p.schema.Get(), query, p.rules)
	duration = time.Since(start)
	span.End()
	if tc != nil {
		RecordValidationDuration("schema_validate", resultFromErrors(result), duration)
	}

	return result
}

func resultFromError(err error) string {
	if err != nil {
		return "error"
	}
	return "success"
}

func resultFromErrors(errs gqlerror.List) string {
	if len(errs) > 0 {
		return "error"
	}
	return "success"
}

// ShutdownWebSockets closes all WebSocket connections, the HTTP server does not keep track of those
func (p *GraphQLProtect) ShutdownWebSockets(ctx context.Context) error {
	if p.websocket == nil {
		return nil
	}
	return p.websocket.Shutdown(ctx)
}

// ShutdownAccessLogging gracefully shuts down access logging
func (p *GraphQLProtect) ShutdownAccessLogging(ctx context.Context) error {
	return p.accessLogging.Shutdown(ctx)
}
