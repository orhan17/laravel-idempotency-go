// Package idempotency makes retries safe in Laravel Go applications. A client
// sends the same Idempotency-Key header with every attempt at one operation,
// such as a payment: the first request runs the handler, and a repeat gets the
// stored response without running it again. It is a port of
// square1/laravel-idempotency.
package idempotency

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/web"
)

// Scope is who shares an idempotency key.
type Scope string

const (
	// ScopeUser keeps each signed-in user's keys apart, and a guest's by IP
	// address.
	ScopeUser Scope = "user"
	// ScopeIP keeps each IP address's keys apart.
	ScopeIP Scope = "ip"
	// ScopeGlobal shares keys between all clients, such as for the event IDs
	// of one trusted webhook sender.
	ScopeGlobal Scope = "global"
)

// InFlight is what a repeat gets while the first request is still running.
type InFlight string

const (
	// Reject answers 409 Conflict with a Retry-After header.
	Reject InFlight = "reject"
	// Wait waits up to Config.WaitTimeout for the first request's response.
	Wait InFlight = "wait"
)

// OnDuplicate is what a repeat gets once the first request has finished.
type OnDuplicate string

const (
	// Replay sends the stored response.
	Replay OnDuplicate = "replay"
	// Refuse answers 409 Conflict.
	Refuse OnDuplicate = "exception"
)

// Config is the package's settings. Register fills it from the environment,
// then applies the functions passed to [New].
type Config struct {
	// TTL is how long a response is stored, and so how long a key protects
	// its operation. IDEMPOTENCY_CACHE_DURATION sets it in seconds, and it
	// defaults to 24 hours.
	TTL time.Duration
	// Store is the name of the cache store for responses and locks, or ""
	// for the application's default one. All servers must share it, so in
	// production, a default store that lives in one server's memory is
	// reported as [ErrLocalStore]. To run on a single server, set "memory"
	// here. IDEMPOTENCY_CACHE_STORE sets it.
	Store string
	// Header is the request header with the key. IDEMPOTENCY_HEADER sets it,
	// and it defaults to "Idempotency-Key".
	Header string
	// Input is the form field with the key, for requests without the header,
	// because a plain HTML form can't send one. The view function
	// idempotencyField renders it. IDEMPOTENCY_INPUT sets it, and it defaults
	// to "_idempotency_key". Set it to "" to read only the header.
	Input string
	// IgnoreEmptyKey lets a request without a key through unprotected, in
	// place of a 400 response. IDEMPOTENCY_IGNORE_EMPTY_KEY sets it.
	IgnoreEmptyKey bool
	// Methods are the request methods the middleware protects. They default
	// to POST, PUT, PATCH and DELETE.
	Methods []string
	// Scope is who shares a key. IDEMPOTENCY_SCOPE sets it, and it defaults
	// to [ScopeUser].
	Scope Scope
	// User, when set, returns the ID that [ScopeUser] keeps keys apart by, in
	// place of the signed-in user's, such as an account's. For "", the
	// request's IP address is used. It also runs for guests, and on routes
	// without authentication, where r.User panics, so check auth.ID first.
	User func(r *web.Request) (string, error)
	// OnDuplicate is what a repeat of a finished request gets.
	// IDEMPOTENCY_ON_DUPLICATE sets it, and it defaults to [Replay].
	OnDuplicate OnDuplicate
	// InFlight is what a repeat of a running request gets.
	// IDEMPOTENCY_ON_IN_FLIGHT sets it, and it defaults to [Reject].
	InFlight InFlight
	// WaitTimeout is how long [Wait] waits. IDEMPOTENCY_WAIT_TIMEOUT sets it
	// in seconds, and it defaults to 2 seconds.
	WaitTimeout time.Duration
	// LockTTL is how long a key stays locked after its server crashed. While
	// a request runs, the package keeps renewing its lock, so LockTTL doesn't
	// limit how long a handler may take. It is also how long a handler may go
	// on after its client disconnected, which a route's timeout no longer
	// ends. IDEMPOTENCY_LOCK_TTL sets it in
	// seconds, and it defaults to 30 seconds.
	LockTTL time.Duration
	// Statuses are the kinds of responses to store. After a response that
	// isn't stored, a repeat runs the handler again.
	Statuses Statuses
}

// Statuses are the kinds of responses to store, all of them by default. Two
// are never stored: a 429 Too Many Requests, because it asks the client to
// repeat the request, and a 5xx of a handler that was cut off by its route's
// timeout, the server's shutdown or its client leaving.
type Statuses struct {
	Success     bool // 2xx
	Redirection bool // 3xx
	ClientError bool // 4xx, except 429
	ServerError bool // 5xx
}

// stores reports whether a response with status is stored.
func (s Statuses) stores(status int) bool {
	switch {
	case status == http.StatusTooManyRequests:
		return false
	case status >= 500:
		return s.ServerError
	case status >= 400:
		return s.ClientError
	case status >= 300:
		return s.Redirection
	}

	return s.Success
}

// Idempotency is the package. Install it with laravel.Options.Packages.
type Idempotency struct {
	configure []func(cfg *Config)
	cfg       Config
	// production is whether the application runs in production.
	production bool
	localStore sync.Once
}

// New returns the package. Each configure function changes the settings that
// Register read from the environment.
func New(configure ...func(cfg *Config)) *Idempotency {
	return &Idempotency{configure: configure}
}

// From returns the application's installed package. It panics when the package
// isn't listed in laravel.Options.Packages.
func From(ctx context.Context) *Idempotency {
	return laravel.ServicesOf[*Idempotency](ctx)
}

// Config returns the settings the package runs with.
func (p *Idempotency) Config() Config {
	cfg := p.cfg
	cfg.Methods = slices.Clone(cfg.Methods)

	return cfg
}

// Register reads and checks the settings.
func (p *Idempotency) Register(app *laravel.Registrar) error {
	env := app.Env()
	seconds := func(name string, fallback int) time.Duration {
		return time.Duration(env.Int(name, fallback)) * time.Second
	}
	cfg := Config{
		TTL:            seconds("IDEMPOTENCY_CACHE_DURATION", 86400),
		Store:          strings.ToLower(env.String("IDEMPOTENCY_CACHE_STORE")),
		Header:         env.String("IDEMPOTENCY_HEADER", "Idempotency-Key"),
		Input:          env.String("IDEMPOTENCY_INPUT", "_idempotency_key"),
		IgnoreEmptyKey: env.Bool("IDEMPOTENCY_IGNORE_EMPTY_KEY", false),
		Methods:        []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete},
		Scope:          Scope(env.String("IDEMPOTENCY_SCOPE", string(ScopeUser))),
		OnDuplicate:    OnDuplicate(env.String("IDEMPOTENCY_ON_DUPLICATE", string(Replay))),
		InFlight:       InFlight(env.String("IDEMPOTENCY_ON_IN_FLIGHT", string(Reject))),
		WaitTimeout:    seconds("IDEMPOTENCY_WAIT_TIMEOUT", 2),
		LockTTL:        seconds("IDEMPOTENCY_LOCK_TTL", 30),
		Statuses:       Statuses{Success: true, Redirection: true, ClientError: true, ServerError: true},
	}
	for _, change := range p.configure {
		change(&cfg)
	}

	methods := make([]string, len(cfg.Methods))
	for i, method := range cfg.Methods {
		methods[i] = strings.ToUpper(method)
	}
	cfg.Methods = methods

	if err := cfg.check(); err != nil {
		return err
	}
	store := cfg.Store
	if store == "" {
		store = app.Config().Cache.Store
	}
	switch store {
	case "discard":
		return errDiscard
	case "failover":
		return errFailover
	}
	p.cfg = cfg
	p.production = app.Config().App.Env == config.Production
	app.Services(p)
	app.Commands(&forgetCommand{})
	app.ViewFuncs(func(context.Context) template.FuncMap {
		return template.FuncMap{"idempotencyField": p.field}
	})

	return nil
}

var errDiscard = errors.New("idempotency: the discard cache store keeps nothing, so every repeat would run its handler again: set IDEMPOTENCY_CACHE_STORE to redis or database, or to memory for a single server")

var errFailover = errors.New("idempotency: the failover cache store reads from another store while the first one is down, so a repeat may not find its response and run its handler again: set IDEMPOTENCY_CACHE_STORE to one store, such as redis or database")

// check returns every setting that can't work.
func (c Config) check() error {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("idempotency: "+format, args...))
	}
	if c.TTL <= 0 {
		fail("Config.TTL (IDEMPOTENCY_CACHE_DURATION) must be positive, not %s", c.TTL)
	}
	if c.LockTTL < time.Second {
		fail("Config.LockTTL (IDEMPOTENCY_LOCK_TTL) must be at least a second, not %s", c.LockTTL)
	}
	if c.WaitTimeout < 0 {
		fail("Config.WaitTimeout (IDEMPOTENCY_WAIT_TIMEOUT) can't be negative, but it is %s", c.WaitTimeout)
	}
	if !isHeaderName(c.Header) {
		fail("Config.Header (IDEMPOTENCY_HEADER) must be a header's name, not %q", c.Header)
	}
	if strings.ContainsAny(c.Input, ".[] ") {
		fail("Config.Input (IDEMPOTENCY_INPUT) must be a plain field name, not %q", c.Input)
	}
	if len(c.Methods) == 0 {
		fail("Config.Methods lists no methods, so nothing would be protected")
	}
	if !slices.Contains([]Scope{ScopeUser, ScopeIP, ScopeGlobal}, c.Scope) {
		fail("the scope (IDEMPOTENCY_SCOPE) must be user, ip or global, not %q", c.Scope)
	}
	if !slices.Contains([]OnDuplicate{Replay, Refuse}, c.OnDuplicate) {
		fail("Config.OnDuplicate (IDEMPOTENCY_ON_DUPLICATE) must be replay or exception, not %q", c.OnDuplicate)
	}
	if !slices.Contains([]InFlight{Reject, Wait}, c.InFlight) {
		fail("the in-flight behavior (IDEMPOTENCY_ON_IN_FLIGHT) must be reject or wait, not %q", c.InFlight)
	}

	return errors.Join(errs...)
}

// isHeaderName reports whether name is a token of RFC 9110.
func isHeaderName(name string) bool {
	return name != "" && !strings.ContainsFunc(name, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", c))
	})
}

// storeOf returns the cache that holds the responses and locks.
func (c Config) storeOf(ctx context.Context) *cache.Cache {
	if c.Store == "" {
		return cache.From(ctx)
	}

	return cache.Use(c.Store).Resolve(ctx)
}

// reportLocalStore reports, once, a production application whose default
// store other servers can't see.
func (p *Idempotency) reportLocalStore(ctx context.Context, store cache.Store) {
	if _, local := store.(*cache.MemoryStore); !local || !p.production || p.cfg.Store != "" {
		return
	}
	p.localStore.Do(func() { laravel.Report(ctx, ErrLocalStore) })
}

// Operation is the protected operation a handler runs for.
type Operation struct {
	// Key is the key the client sent.
	Key string
	// Scope is who the key belongs to, such as "user:42", "ip:192.0.2.1" or
	// "global:".
	Scope string
}

type operationKey struct{}

// Current returns the operation that the request in ctx runs, and false on a
// request the middleware didn't protect. Store its key beside what the handler
// creates, under a unique index, to stay safe even when a server crashes
// between the handler's work and the stored response.
func Current(ctx context.Context) (Operation, bool) {
	op, ok := ctx.Value(operationKey{}).(Operation)

	return op, ok
}
