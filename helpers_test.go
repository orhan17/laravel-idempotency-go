package idempotency_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	idempotency "github.com/orhan17/laravel-idempotency-go"
)

// User is a user the X-User header signs in.
type User struct{ ID string }

func (u User) AuthIdentifier() string    { return u.ID }
func (u User) AuthPassword() string      { return "" }
func (u User) AuthRememberToken() string { return "" }

func byHeader(r *web.Request) (*User, error) {
	if id := r.Header.Get("X-User"); id != "" {
		return &User{ID: id}, nil
	}

	return nil, nil
}

// setup describes an application with one protected route, /orders.
type setup struct {
	configure  func(cfg *idempotency.Config)
	handler    func(r *web.Request, run int64) *web.Response
	middleware []web.Middleware
	store      cache.Store
	timeout    time.Duration
	routes     func(route *routing.Router)
	options    func(options *laravel.Options)
}

// app is an application served over real connections.
type app struct {
	t    testing.TB
	url  string
	runs atomic.Int64

	mu       sync.Mutex
	reported []error
}

func start(t testing.TB, s setup) *app {
	t.Helper()

	a := &app{t: t}
	configure := func(cfg *idempotency.Config) {
		if s.configure != nil {
			s.configure(cfg)
		}
	}
	handler := func(r *web.Request) *web.Response {
		run := a.runs.Add(1)
		if s.handler == nil {
			return web.Created(map[string]any{"run": run})
		}

		return s.handler(r, run)
	}
	middleware := s.middleware
	if middleware == nil {
		middleware = []web.Middleware{idempotency.Middleware{}}
	}
	options := laravel.Options{
		Config:   laraveltest.Config(),
		Env:      config.NewEnv(nil),
		Logger:   slog.New(slog.DiscardHandler),
		Cache:    s.store,
		Packages: []laravel.Package{idempotency.New(configure)},
		Errors: web.Errors{Report: func(_ context.Context, err error) {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.reported = append(a.reported, err)
		}},
		Routes: laravel.Routes{Bare: func(route *routing.Router, _ *config.Config) {
			route = route.Middleware(middleware...)
			if s.timeout != 0 {
				route = route.Timeout(s.timeout)
			}
			route.Match([]string{"GET", "POST", "PUT", "PATCH", "DELETE"}, "/orders", handler)
			if s.routes != nil {
				s.routes(route)
			}
		}},
	}
	if s.options != nil {
		s.options(&options)
	}
	application, err := laravel.New(options)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(application)
	t.Cleanup(func() {
		server.Close()
		application.Close()
	})
	a.url = server.URL

	return a
}

func (a *app) assertRuns(want int64) {
	a.t.Helper()
	if got := a.runs.Load(); got != want {
		a.t.Fatalf("the handler ran %d times, want %d", got, want)
	}
}

func (a *app) assertReported(target error) {
	a.t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, err := range a.reported {
		if errors.Is(err, target) {
			return
		}
	}
	a.t.Fatalf("reported %v, want %v", a.reported, target)
}

func (a *app) assertNothingReported() {
	a.t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.reported) > 0 {
		a.t.Fatalf("reported %v, want nothing", a.reported)
	}
}

// answer is a response read to its end.
type answer struct {
	t      testing.TB
	status int
	header http.Header
	body   string
}

type change func(r *http.Request)

func header(name string, values ...string) change {
	return func(r *http.Request) { r.Header[http.CanonicalHeaderKey(name)] = values }
}

func key(value string) change   { return header("Idempotency-Key", value) }
func user(id string) change     { return header("X-User", id) }
func method(name string) change { return func(r *http.Request) { r.Method = name } }

func path(target string) change {
	return func(r *http.Request) {
		u, err := r.URL.Parse(target)
		if err != nil {
			panic(err)
		}
		r.URL = u
	}
}

func body(contentType, content string) change {
	return func(r *http.Request) {
		r.Header.Set("Content-Type", contentType)
		r.Body = io.NopCloser(bytes.NewReader([]byte(content)))
		r.ContentLength = int64(len(content))
	}
}

func asJSON(content string) change { return body("application/json", content) }

func (a *app) request(changes ...change) *http.Request {
	r, err := http.NewRequest(http.MethodPost, a.url+"/orders", nil)
	if err != nil {
		panic(err)
	}
	r.Header.Set("Accept", "application/json")
	for _, apply := range changes {
		apply(r)
	}

	return r
}

// try sends a request, and is safe to call from any goroutine.
func (a *app) try(changes ...change) (answer, error) {
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(a.request(changes...))
	if err != nil {
		return answer{}, err
	}
	defer res.Body.Close()
	content, err := io.ReadAll(res.Body)

	return answer{t: a.t, status: res.StatusCode, header: res.Header, body: string(content)}, err
}

func (a *app) send(changes ...change) answer {
	a.t.Helper()
	got, err := a.try(changes...)
	if err != nil {
		a.t.Fatal(err)
	}

	return got
}

func (got answer) want(status int, content string) answer {
	got.t.Helper()
	if got.status != status || got.body != content {
		got.t.Fatalf("got %d %s, want %d %s", got.status, got.body, status, content)
	}

	return got
}

func (got answer) wantStatus(status int) answer {
	got.t.Helper()
	if got.status != status {
		got.t.Fatalf("got %d %s, want %d", got.status, got.body, status)
	}

	return got
}

func (got answer) wantHeader(name, value string) answer {
	got.t.Helper()
	if found := got.header.Get(name); found != value {
		got.t.Fatalf("%s is %q, want %q", name, found, value)
	}

	return got
}

func (got answer) replayed(value string) answer {
	got.t.Helper()

	return got.wantHeader("Idempotency-Replayed", value)
}

// within fails the test unless check turns true in time.
func within(t testing.TB, limit time.Duration, what string, check func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if check() {
			return
		}
	}
	t.Fatalf("%s didn't happen within %s", what, limit)
}

var signedIn = []web.Middleware{auth.Via(byHeader), idempotency.Middleware{}}

// faultyStore is a memory store whose calls a test makes fail.
type faultyStore struct {
	*cache.MemoryStore
	get     func() error
	put     func(value []byte) error
	acquire func(owner string) (bool, error, bool)
	release func() error
}

func (s *faultyStore) Get(ctx context.Context, key string) ([]byte, error) {
	if s.get != nil {
		if err := s.get(); err != nil {
			return nil, err
		}
	}

	return s.MemoryStore.Get(ctx, key)
}

func (s *faultyStore) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.put != nil {
		if err := s.put(value); err != nil {
			return err
		}
	}

	return s.MemoryStore.Put(ctx, key, value, ttl)
}

func (s *faultyStore) AcquireLock(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	if s.acquire != nil {
		if ok, err, answered := s.acquire(owner); answered {
			return ok, err
		}
	}

	return s.MemoryStore.AcquireLock(ctx, name, owner, ttl)
}

func (s *faultyStore) ReleaseLock(ctx context.Context, name, owner string) (bool, error) {
	if s.release != nil {
		if err := s.release(); err != nil {
			return false, err
		}
	}

	return s.MemoryStore.ReleaseLock(ctx, name, owner)
}
