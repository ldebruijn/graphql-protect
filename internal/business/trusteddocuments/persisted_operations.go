package trusteddocuments // nolint:revive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/ldebruijn/graphql-protect/internal/business/gql"
	"github.com/ldebruijn/graphql-protect/internal/business/validation"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

var (
	persistedOpsCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "graphql_protect",
		Subsystem: "persisted_operations",
		Name:      "result_count",
		Help:      "The results of the persisted operations rule",
	},
		[]string{"state", "result"},
	)
	loadingResultCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: "graphql_protect",
		Subsystem: "persisted_operations",
		Name:      "load_result_count",
		Help:      "Counter tracking loading behavior and results",
	},
		[]string{"type", "result"},
	)
	uniqueHashesInMemGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: "graphql_protect",
		Subsystem: "persisted_operations",
		Name:      "unique_hashes_in_memory_count",
		Help:      "number of unique hashes in memory",
	}, []string{},
	)
)

type ReloadFailureStrategy string

var ReloadFailureStrategyIgnore ReloadFailureStrategy = "ignore-failure"
var ReloadFailureStrategyReject ReloadFailureStrategy = "reject-on-failure"

type ErrorPayload struct {
	Errors gqlerror.List `json:"errors"`
}

type ErrorMessage struct {
	Message string `json:"message"`
}

type Config struct {
	Enabled             bool         `yaml:"enabled"`
	EnableDebugEndpoint bool         `yaml:"enable_debug_endpoint"`
	RejectOnFailure     bool         `yaml:"reject_on_failure"`
	Loader              LoaderConfig `yaml:"loader"`
}

func DefaultConfig() Config {
	return Config{
		Enabled:         false,
		RejectOnFailure: true,
		Loader: LoaderConfig{
			Type:     "local",
			Location: "./store",
			Reload: struct {
				Enabled  bool          `yaml:"enabled"`
				Interval time.Duration `yaml:"interval"`
				Timeout  time.Duration `yaml:"timeout"`
			}(struct {
				Enabled  bool
				Interval time.Duration
				Timeout  time.Duration
			}{
				Enabled:  true,
				Interval: 5 * time.Minute,
				Timeout:  10 * time.Second,
			}),
		},
	}
}

type LoaderConfig struct {
	Type     string `yaml:"type"`
	Location string `yaml:"location"`
	// Configuration for auto-reloading persisted operations
	Reload struct {
		Enabled  bool          `yaml:"enabled"`
		Interval time.Duration `yaml:"interval"`
		Timeout  time.Duration `yaml:"timeout"`
	}
}

var ErrNoLoaderSupplied = errors.New("no remoteLoader supplied")
var ErrNoHashFound = errors.New("no hash found")
var ErrPersistedQueryNotFound = errors.New("PersistedQueryNotFound")
var ErrPersistedOperationNotFound = errors.New("PersistedOperationNotFound")
var ErrReloadIntervalTooShort = errors.New("load interval cannot be less than 10 seconds")

type Handler struct {
	log *slog.Logger
	cfg Config
	// this has the opportunity to grow indefinitely, might wat to replace with a fixed-cap cache
	// or something like an LRU with a TTL
	cache         map[string]PersistedOperation
	refreshTicker *time.Ticker
	refreshLock   sync.Mutex

	loader Loader
	done   chan bool
	lock   sync.RWMutex
}

func init() {
	prometheus.MustRegister(persistedOpsCounter, loadingResultCounter, uniqueHashesInMemGauge)
}

func NewPersistedOperations(log *slog.Logger, cfg Config, loader Loader) (*Handler, error) {
	if loader == nil {
		return nil, ErrNoLoaderSupplied
	}

	if cfg.Loader.Reload.Enabled && cfg.Loader.Reload.Interval < 10*time.Second {
		return nil, ErrReloadIntervalTooShort
	}

	refreshTicker := func() *time.Ticker {
		if !cfg.Loader.Reload.Enabled {
			return nil
		}
		return time.NewTicker(cfg.Loader.Reload.Interval)
	}()
	// buffered in case we don't have reloading enabled
	done := make(chan bool, 1)

	poh := &Handler{
		log:           log,
		cfg:           cfg,
		cache:         map[string]PersistedOperation{},
		loader:        loader,
		refreshTicker: refreshTicker,
		done:          done,
		lock:          sync.RWMutex{},
		refreshLock:   sync.Mutex{},
	}

	err := poh.load(ReloadFailureStrategyIgnore)
	if err != nil {
		return nil, err
	}

	poh.reloadProcessor()

	return poh, nil
}

// SwapHashForQuery runs of the persisted operations handler
// it uses the configuration supplied to decide its behavior
func (p *Handler) SwapHashForQuery(next http.Handler) http.Handler { // nolint:funlen,cyclop
	fn := func(w http.ResponseWriter, r *http.Request) {
		if !p.cfg.Enabled || r.Method != "POST" {
			next.ServeHTTP(w, r)
			return
		}

		var errs gqlerror.List

		payload, err := gql.ParseRequestPayload(r)
		if err != nil {
			p.log.Warn("error decoding payload", "err", err)
			if p.cfg.RejectOnFailure {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				res, _ := json.Marshal(ErrorPayload{Errors: gqlerror.List{gqlerror.Wrap(err)}})
				_, _ = w.Write(res)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		for i, data := range payload {
			payload[i], err = p.Resolve(data)
			if err != nil {
				errs = append(errs, gqlerror.Wrap(err))
			}
		}

		if len(errs) > 0 {
			// if any error occurred we fail
			res, _ := json.Marshal(ErrorPayload{Errors: errs})
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(res)
			return
		}

		var bts []byte
		// forward batched request
		if len(payload) > 1 {
			bts, err = json.Marshal(payload)
			if err != nil {
				// handle
				next.ServeHTTP(w, r)
				return
			}
		} else if len(payload) == 1 {
			// forward regular request
			bts, err = json.Marshal(payload[0])
			if err != nil {
				// handle
				next.ServeHTTP(w, r)
				return
			}
		}

		// overwrite request body with new payload
		r.Body = io.NopCloser(bytes.NewBuffer(bts))
		r.ContentLength = int64(len(bts))

		next.ServeHTTP(w, r)
	}
	return http.HandlerFunc(fn)
}

// Resolve swaps the hash of a single operation for its query, following the configured behavior
func (p *Handler) Resolve(data gql.RequestData) (gql.RequestData, error) {
	if !p.cfg.Enabled {
		return data, nil
	}

	if !p.cfg.RejectOnFailure && data.Query != "" {
		persistedOpsCounter.WithLabelValues("unknown", "allowed").Inc()
		return data, nil
	}

	hash, err := hashFromPayload(data)
	if err != nil {
		persistedOpsCounter.WithLabelValues("error", "rejected").Inc()
		return data, ErrPersistedQueryNotFound
	}

	p.lock.RLock()
	operation, ok := p.cache[hash]
	p.lock.RUnlock()

	if !ok {
		// hash not found, fail
		persistedOpsCounter.WithLabelValues("unknown", "rejected").Inc()
		return data, ErrPersistedOperationNotFound
	}

	data.Query = operation.Operation
	data.Extensions.PersistedQuery = nil
	data.OperationName = operation.Name

	persistedOpsCounter.WithLabelValues("known", "allowed").Inc()
	return data, nil
}

func (p *Handler) GetTrustedDocuments() map[string]PersistedOperation {
	p.lock.RLock()
	defer p.lock.RUnlock()
	return p.cache
}

func (p *Handler) Validate(validate func(data gql.RequestData) gqlerror.List) []validation.Error {
	p.lock.RLock()
	defer p.lock.RUnlock()
	var errs []validation.Error
	for hash, operation := range p.cache {
		data := gql.RequestData{
			Query:         operation.Operation,
			OperationName: operation.Name,
		}
		err := validate(data)

		if len(err) > 0 {
			valErr := validation.Wrap(err)
			valErr.Hash = hash
			errs = append(errs, valErr)
		}
	}

	return errs
}

func (p *Handler) load(failureStrategy ReloadFailureStrategy) error {
	newState, err := p.loader.Load(context.Background())
	if err != nil {
		p.log.Error("error loading persisted operations", "err", err)
		loadingResultCounter.WithLabelValues(p.loader.Type(), "failure").Inc()
		if failureStrategy == ReloadFailureStrategyReject {
			return err
		}
		// implicit fall through for other failure types
	}

	if newState != nil {
		p.lock.Lock()
		p.cache = newState
		p.lock.Unlock()
	}

	p.log.Info(fmt.Sprintf("Total number of unique operation hashes: %d", len(newState)))
	uniqueHashesInMemGauge.WithLabelValues().Set(float64(len(newState)))

	loadingResultCounter.WithLabelValues(p.loader.Type(), "success").Inc()

	return nil
}

func (p *Handler) reloadProcessor() {
	if !p.cfg.Loader.Reload.Enabled {
		return
	}

	go func() {
		for {
			select {
			case <-p.done:
				return
			case <-p.refreshTicker.C:
				if !p.refreshLock.TryLock() {
					p.log.Warn("Refresh ticker still running while next tick")
					continue
				}
				err := p.load(ReloadFailureStrategyReject)
				p.refreshLock.Unlock()
				if err != nil {
					continue
				}
			}
		}
	}()
}

func (p *Handler) Shutdown() {
	p.done <- true
}

func hashFromPayload(payload gql.RequestData) (string, error) {
	if payload.Extensions.PersistedQuery == nil {
		return "", ErrNoHashFound
	}

	hash := payload.Extensions.PersistedQuery.Sha256Hash
	if hash == "" {
		return "", ErrNoHashFound
	}

	return hash, nil
}
