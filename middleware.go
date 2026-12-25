package idempotency

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/cache"
	"go.laravel.com/web"
)

const (
	// ReplayedHeader is the response header that marks a stored response. Its
	// value is the request's key.
	ReplayedHeader = "Idempotency-Replayed"

	maxKeyLength = 255
	pollInterval = 100 * time.Millisecond
	// storeTimeout bounds the cache calls that must finish although the
	// client left.
	storeTimeout = 10 * time.Second
)

// Middleware protects a route's operations from running twice. List it after
// the route's authentication:
//
//	route.Middleware(auth.Authenticate{}, idempotency.Middleware{}).
//		Post("/payments", payments.Store)
//
// The fields override the package's [Config] for the route.
type Middleware struct {
	// InFlight overrides Config.InFlight.
	InFlight InFlight
	// Scope overrides Config.Scope.
	Scope Scope
}

// Handle runs the handler for a new key, and answers a repeat with the stored
// response.
func (m Middleware) Handle(r *web.Request, next web.Next) *web.Response {
	cfg := From(r).cfg
	cfg.InFlight = cmp.Or(m.InFlight, cfg.InFlight)
	cfg.Scope = cmp.Or(m.Scope, cfg.Scope)

	// A live validation request never does the operation, so it must not take
	// the key from the request that does.
	if !slices.Contains(cfg.Methods, r.Method) || r.IsAttemptingPrecognition() {
		return next(r)
	}
	if err := cfg.check(); err != nil {
		return web.Fail(misconfigured("%w", err))
	}
	if err := checkOrder(r.Route()); err != nil {
		return web.Fail(err)
	}

	key, refused := keyOf(r, cfg)
	if refused != nil {
		return refused
	}
	if key == "" {
		return next(r)
	}
	scope, err := scopeOf(r, cfg)
	if err != nil {
		return web.Fail(err)
	}
	fingerprint, err := fingerprintOf(r)
	if err != nil {
		return web.Fail(err)
	}

	store := cache.From(r)
	if cfg.Store != "" {
		store = cache.Use(cfg.Store).Resolve(r)
	}
	if _, discards := store.Store().(cache.DiscardStore); discards {
		return web.Fail(misconfigured("%w", errDiscard))
	}

	o := operation{
		Operation:   Operation{Key: key, Scope: scope},
		cfg:         cfg,
		store:       store,
		fingerprint: fingerprint,
		name:        nameOf(scope, key),
	}

	return o.handle(r, next)
}

// checkOrder returns an error for a route where a stored response could reach
// a client that the route's authentication would have turned away.
func checkOrder(route web.Route) error {
	if route.URI == "" && len(route.Middleware) == 0 {
		return misconfigured("it runs before the route is known, so it can't tell users apart: add idempotency.Middleware{} to routes, not to the global middleware")
	}
	self := reflect.TypeFor[Middleware]()
	at := slices.Index(route.Middleware, self.PkgPath()+"."+self.Name())
	if at < 0 {
		return nil
	}
	for _, name := range route.Middleware[at+1:] {
		if strings.HasPrefix(name, "go.laravel.com/auth.") {
			return misconfigured("%s runs after it on %s, so a repeat would get the stored response without that check: list idempotency.Middleware{} last, as in route.Middleware(auth.Authenticate{}, idempotency.Middleware{})", name, route.URI)
		}
	}

	return nil
}

// keyOf returns the request's key, "" for a request to let through, or the
// response that refuses the request.
func keyOf(r *web.Request, cfg Config) (string, *web.Response) {
	keys := r.Header.Values(cfg.Header)
	invalid := func(message string) (string, *web.Response) {
		return "", refuse(http.StatusBadRequest, ErrInvalidKey, message)
	}
	switch {
	case len(keys) == 0 || len(keys) == 1 && keys[0] == "":
		if cfg.IgnoreEmptyKey {
			return "", nil
		}

		return "", refuse(http.StatusBadRequest, ErrMissingKey, fmt.Sprintf("The %s header is required.", cfg.Header))
	case len(keys) > 1:
		return invalid("The idempotency key can be sent only once.")
	}

	key := keys[0]
	switch {
	case strings.TrimSpace(key) == "":
		return invalid("The idempotency key can't be blank.")
	case len(key) > maxKeyLength:
		return invalid(fmt.Sprintf("The idempotency key can't be longer than %d bytes.", maxKeyLength))
	case strings.ContainsFunc(key, func(c rune) bool { return c < 0x20 || c == 0x7f }):
		return invalid("The idempotency key can't contain control characters.")
	}

	return key, nil
}

// scopeOf returns who the request's key belongs to.
func scopeOf(r *web.Request, cfg Config) (string, error) {
	switch cfg.Scope {
	case ScopeGlobal:
		return "global:", nil
	case ScopeUser:
		id := ""
		if cfg.User == nil {
			id = auth.ID(r)
		} else {
			var err error
			if id, err = cfg.User(r); err != nil {
				return "", err
			}
		}
		if id != "" {
			return "user:" + id, nil
		}
	}
	if r.IP() == "" {
		return "", misconfigured("the request has no IP address to keep its key apart by")
	}

	return "ip:" + r.IP(), nil
}

// nameOf returns the name of a key's response and lock in the cache. The
// scope's length keeps a scope and key from reading as another pair.
func nameOf(scope, key string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d:%s%s", len(scope), scope, key))

	return hex.EncodeToString(sum[:])
}

// operation is one protected request.
type operation struct {
	Operation
	cfg         Config
	store       *cache.Cache
	fingerprint string
	name        string
}

func (o operation) responseName() string { return "idempotency:response:" + o.name }

// handle answers from the stored response, or runs the handler once it holds
// the key's lock.
func (o operation) handle(r *web.Request, next web.Next) *web.Response {
	lock := o.store.Lock("idempotency:lock:"+o.name, o.cfg.LockTTL)
	deadline := time.Now().Add(o.cfg.WaitTimeout)
	for {
		if res, err := o.stored(r); err != nil {
			return web.Fail(err)
		} else if res != nil {
			return res
		}

		acquired, err := lock.Acquire(r)
		if err != nil {
			return web.Fail(fmt.Errorf("idempotency: locking a key: %w", err))
		}
		if acquired {
			return o.run(r, next, lock)
		}
		if o.cfg.InFlight == Reject {
			return inProgress("A request with this idempotency key is already being processed.")
		}

		left := time.Until(deadline)
		if left <= 0 {
			return inProgress("The request with this idempotency key is still being processed.")
		}
		// The jitter keeps many waiting repeats from asking all at once.
		timer := time.NewTimer(min(left, pollInterval+rand.N(pollInterval/4)))
		select {
		case <-r.Done():
			timer.Stop()
			return web.Fail(r.Err())
		case <-timer.C:
		}
	}
}

// stored returns the answer to a repeat of a finished request, or nil when no
// response is stored.
func (o operation) stored(r *web.Request) (*web.Response, error) {
	saved, found, err := o.store.Get[savedResponse](r, o.responseName())
	if err != nil {
		return nil, fmt.Errorf("idempotency: reading a stored response: %w", err)
	}
	if !found {
		return nil, nil
	}
	if err := saved.check(); err != nil {
		return nil, err
	}

	switch {
	case saved.Fingerprint != o.fingerprint:
		return refuse(http.StatusUnprocessableEntity, ErrMismatch, "This idempotency key was already used for a different request."), nil
	case o.cfg.OnDuplicate == Refuse:
		return refuse(http.StatusConflict, ErrDuplicate, "This request was already processed."), nil
	case !saved.Replayable:
		return refuse(http.StatusConflict, ErrUnreplayable, "This request was already processed, but its response can't be sent again."), nil
	}

	return saved.response(o.Key), nil
}

// run runs the handler while holding lock, and stores its response.
func (o operation) run(r *web.Request, next web.Next, lock *cache.AtomicLock) *web.Response {
	// The first request may have finished between this one's look for its
	// response and the lock.
	keepLock := false
	stopRenewing := renew(r, lock, o.cfg.LockTTL)
	defer func() {
		stopRenewing()
		if keepLock {
			return
		}
		if _, err := lock.Release(r); err != nil {
			laravel.Report(r, fmt.Errorf("idempotency: releasing a key's lock: %w", err))
		}
	}()
	if res, err := o.stored(r); err != nil {
		return web.Fail(err)
	} else if res != nil {
		return res
	}

	ctx, detached := detach(context.WithValue(r.Context(), operationKey{}, o.Operation), o.cfg.LockTTL)
	streams := false
	defer func() { detached.end(streams) }()

	res := next(r.WithContext(ctx))
	streams = isStream(r, res)
	if o.cfg.Statuses.stores(statusOf(res)) {
		keepLock = !o.save(r, res, streams)
	}

	return res
}

// save stores res, and reports whether a repeat is answered from the cache.
func (o operation) save(r *web.Request, res *web.Response, streams bool) bool {
	// The client that left before its response is the one that repeats the
	// request, so its response is stored all the same.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r), storeTimeout)
	defer cancel()

	full := save(res, o.fingerprint, !streams)
	err := o.store.Put(ctx, o.responseName(), full, o.cfg.TTL)
	if err == nil {
		return true
	}
	laravel.Report(r, fmt.Errorf("%w: %w", ErrNotStored, err))
	if streams {
		return false
	}

	// The store may refuse only a body this large. Without the body, a repeat
	// still doesn't run the handler again.
	return o.store.Put(ctx, o.responseName(), save(res, o.fingerprint, false), o.cfg.TTL) == nil
}
