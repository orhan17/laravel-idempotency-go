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
	"go.laravel.com/db"
	"go.laravel.com/web"
)

const (
	// ReplayedHeader is the response header that marks a stored response. Its
	// value is the request's key.
	ReplayedHeader = "Idempotency-Replayed"

	maxKeyLength = 255
	pollInterval = 100 * time.Millisecond
	// storeTimeout bounds each attempt to store a response.
	storeTimeout = 5 * time.Second
)

// Middleware protects a route's operations from running twice. List it after
// the route's authentication:
//
//	route.Middleware(auth.Authenticate{}, idempotency.Middleware{}).
//		Post("/payments", payments.Store)
//
// The fields override the package's [Config] for the route. When a group and
// its route both list the middleware, the fields the route sets win, and the
// request is protected once, where the route lists it.
//
// The handler must do its work before it returns, so a route served by a
// standard [http.Handler] is refused.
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

	// A live validation request never does the operation, so it must not take
	// the key from the request that does.
	if !slices.Contains(cfg.Methods, r.Method) || r.IsAttemptingPrecognition() {
		return next(r)
	}
	if _, protected := Current(r); protected {
		return next(r)
	}
	outer, _ := r.Value(outerKey{}).(outerMiddleware)
	m = Middleware{InFlight: cmp.Or(m.InFlight, outer.InFlight), Scope: cmp.Or(m.Scope, outer.Scope)}
	if listed := positions(r.Route()); outer.count+1 < len(listed) {
		// The one listed last protects the request, with every setting.
		return next(r.WithContext(context.WithValue(r.Context(), outerKey{}, outerMiddleware{m, outer.count + 1})))
	}
	cfg.InFlight = cmp.Or(m.InFlight, cfg.InFlight)
	cfg.Scope = cmp.Or(m.Scope, cfg.Scope)
	if err := cfg.check(); err != nil {
		return web.Fail(misconfigured("%w", err))
	}
	if err := checkRoute(r); err != nil {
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
	switch store.Store().(type) {
	case cache.DiscardStore, *cache.DiscardStore:
		return web.Fail(misconfigured("%w", errDiscard))
	case *cache.FailoverStore:
		return web.Fail(misconfigured("%w", errFailover))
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

type outerKey struct{}

// outerMiddleware is what the outer ones of several listed middleware leave to
// the innermost one.
type outerMiddleware struct {
	Middleware
	count int
}

var selfName = reflect.TypeFor[Middleware]().PkgPath() + "." + reflect.TypeFor[Middleware]().Name()

// positions returns where the route lists the middleware.
func positions(route web.Route) []int {
	var at []int
	for i, name := range route.Middleware {
		if name == selfName {
			at = append(at, i)
		}
	}

	return at
}

// guards are Laravel's middleware that may turn a request away because of who
// sent it.
var guards = []string{
	"go.laravel.com/auth.",
	"go.laravel.com/middleware.ValidateSignature",
	"go.laravel.com/middleware.ValidateCSRFToken",
	"go.laravel.com/middleware.FeatureRequirement",
}

// checkRoute returns an error for a request the middleware can't protect where
// it is listed.
func checkRoute(r *web.Request) error {
	route := r.Route()
	switch {
	case route.URI == "" && len(route.Middleware) == 0:
		return misconfigured("it runs before the route is known, so it can't tell users apart: add idempotency.Middleware{} to routes, not to the global middleware")
	case route.Standard:
		return misconfigured("%s is served by a standard http.Handler, which does its work after the middleware has returned: use a handler that returns a *web.Response", route.URI)
	case db.InTransaction(r):
		return misconfigured("%s runs it inside a database transaction, so a response would be stored for work that may still be rolled back: begin the transaction after idempotency.Middleware{}, or in the handler", route.URI)
	}

	at := positions(route)
	if len(at) == 0 {
		return nil
	}
	for _, name := range route.Middleware[at[len(at)-1]+1:] {
		if slices.ContainsFunc(guards, func(guard string) bool { return strings.HasPrefix(name, guard) }) {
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
	// A handler that was cut off says nothing about the operation, and its 503
	// would answer every repeat until the key expires.
	cutOff := ctx.Err() != nil && statusOf(res) >= http.StatusInternalServerError
	if !cutOff && o.cfg.Statuses.stores(statusOf(res)) {
		keepLock = !o.save(r, res, streams)
	}

	return res
}

// save stores res, and reports whether a repeat is answered from the cache.
func (o operation) save(r *web.Request, res *web.Response, streams bool) bool {
	err := o.put(r, save(res, o.fingerprint, !streams))
	if err == nil {
		return true
	}
	laravel.Report(r, fmt.Errorf("%w: %w", ErrNotStored, err))

	// The store may refuse only a body this large. Without the body, a repeat
	// still doesn't run the handler again.
	return o.put(r, save(res, o.fingerprint, false)) == nil
}

// put stores saved although the client may have left: it is the one that
// repeats the request.
func (o operation) put(r *web.Request, saved savedResponse) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r), storeTimeout)
	defer cancel()

	return o.store.Put(ctx, o.responseName(), saved, o.cfg.TTL)
}
