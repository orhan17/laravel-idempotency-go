package idempotency_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/web"

	idempotency "github.com/orhan17/laravel-idempotency-go"
)

// gate is a handler that a test holds until it opens it.
type gate struct {
	entered chan struct{}
	open    chan struct{}
}

func newGate() gate { return gate{make(chan struct{}, 100), make(chan struct{})} }

func (g gate) handle(r *web.Request, run int64) *web.Response {
	g.entered <- struct{}{}
	<-g.open

	return web.Created(map[string]any{"run": run})
}

// background sends a request without waiting for its response.
func (a *app) background(changes ...change) <-chan answer {
	answers := make(chan answer, 1)
	go func() {
		got, err := a.try(changes...)
		if err != nil {
			got.body = err.Error()
		}
		answers <- got
	}()

	return answers
}

func TestARepeatOfARunningRequestIsRejected(t *testing.T) {
	t.Parallel()
	g := newGate()
	a := start(t, setup{handler: g.handle})
	first := a.background(key("k"))
	<-g.entered
	a.send(key("k")).want(409, `{"message":"A request with this idempotency key is already being processed."}`).wantHeader("Retry-After", "1")
	close(g.open)
	(<-first).want(201, `{"run":1}`)
	a.send(key("k")).want(201, `{"run":1}`).replayed("k")
	a.assertRuns(1)
	a.assertNothingReported()
}

func wait(cfg *idempotency.Config) {
	cfg.InFlight, cfg.WaitTimeout = idempotency.Wait, 10*time.Second
}

func TestAWaitingRepeatGetsTheResponse(t *testing.T) {
	t.Parallel()
	g := newGate()
	a := start(t, setup{handler: g.handle, configure: wait})
	first := a.background(key("k"))
	<-g.entered
	second := a.background(key("k"))
	select {
	case got := <-second:
		t.Fatalf("the repeat didn't wait: %d %s", got.status, got.body)
	case <-time.After(300 * time.Millisecond):
	}
	close(g.open)
	(<-first).want(201, `{"run":1}`).replayed("")
	(<-second).want(201, `{"run":1}`).replayed("k")
	a.assertRuns(1)
}

func TestAWaitEndsAtItsTimeout(t *testing.T) {
	t.Parallel()
	g := newGate()
	a := start(t, setup{handler: g.handle, configure: func(cfg *idempotency.Config) {
		cfg.InFlight, cfg.WaitTimeout = idempotency.Wait, 250*time.Millisecond
	}})
	first := a.background(key("k"))
	<-g.entered
	began := time.Now()
	a.send(key("k")).want(409, `{"message":"The request with this idempotency key is still being processed."}`).wantHeader("Retry-After", "1")
	if took := time.Since(began); took < 250*time.Millisecond || took > 5*time.Second {
		t.Fatalf("the wait took %s", took)
	}
	close(g.open)
	<-first
}

func TestAWaitingRepeatTakesOverWhenNothingWasStored(t *testing.T) {
	t.Parallel()
	g := newGate()
	a := start(t, setup{
		configure: func(cfg *idempotency.Config) { wait(cfg); cfg.Statuses.ServerError = false },
		handler: func(r *web.Request, run int64) *web.Response {
			if run == 1 {
				g.handle(r, run)

				return web.Abort(500)
			}

			return web.Text("second")
		},
	})
	first := a.background(key("k"))
	<-g.entered
	second := a.background(key("k"))
	time.Sleep(150 * time.Millisecond)
	close(g.open)
	(<-first).wantStatus(500)
	(<-second).want(200, "second").replayed("")
}

func TestARouteOverridesInFlight(t *testing.T) {
	t.Parallel()
	g := newGate()
	a := start(t, setup{handler: g.handle, configure: wait, middleware: []web.Middleware{idempotency.Middleware{InFlight: idempotency.Reject}}})
	first := a.background(key("k"))
	<-g.entered
	began := time.Now()
	a.send(key("k")).wantStatus(409)
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("the repeat waited %s", took)
	}
	close(g.open)
	<-first
}

// race sends many repeats at once, and checks that one ran and all others got
// its response.
func race(t *testing.T, a *app) {
	t.Helper()
	const clients = 25
	answers := make([]answer, clients)
	errs := make([]error, clients)
	var all sync.WaitGroup
	for i := range clients {
		all.Go(func() { answers[i], errs[i] = a.try(key("race"), asJSON(`{"total":10}`)) })
	}
	all.Wait()
	fresh := 0
	for i, got := range answers {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		got.want(201, `{"run":1}`)
		if got.header.Get("Idempotency-Replayed") == "" {
			fresh++
		}
	}
	if fresh != 1 {
		t.Fatalf("%d responses weren't replays, want 1", fresh)
	}
	a.assertRuns(1)
	a.assertNothingReported()
}

func slowly(_ *web.Request, run int64) *web.Response {
	time.Sleep(50 * time.Millisecond)

	return web.Created(map[string]any{"run": run})
}

func TestConcurrentRepeatsRunOnceInMemory(t *testing.T) {
	t.Parallel()
	race(t, start(t, setup{handler: slowly, configure: wait}))
}

func TestConcurrentRepeatsRunOnceInADatabase(t *testing.T) {
	t.Parallel()
	a := start(t, setup{handler: slowly, configure: wait, options: func(options *laravel.Options) {
		env := config.NewEnv(map[string]string{
			"APP_ENV": "testing", "APP_KEY": options.Config.App.Key,
			"DATABASE_URL": "sqlite://" + filepath.Join(t.TempDir(), "test.sqlite"), "CACHE_STORE": "database",
		})
		options.Config, options.Env = nil, env
		options.Drivers = []db.Driver{sqlite.Driver}
		options.Migrations = []db.Migration{{Name: "0001_cache", Run: cache.CreateTables}}
		migrate(t, *options)
	}})
	race(t, a)
}

func migrate(t *testing.T, options laravel.Options) {
	t.Helper()
	application, err := laravel.New(options)
	if err != nil {
		t.Fatal(err)
	}
	defer application.Close()
	if err := cache.CreateTables(application.Context(context.Background())); err != nil {
		t.Fatal(err)
	}
}

// Two servers share only Redis.
func TestConcurrentRepeatsRunOnceOnTwoServersWithRedis(t *testing.T) {
	t.Parallel()
	url := os.Getenv("IDEMPOTENCY_TEST_REDIS_URL")
	if url == "" {
		t.Skip("set IDEMPOTENCY_TEST_REDIS_URL to a throwaway Redis")
	}
	var runs atomic.Int64
	prefix := fmt.Sprintf("test-%d:", time.Now().UnixNano())
	server := func() *app {
		return start(t, setup{
			configure: wait,
			handler: func(r *web.Request, _ int64) *web.Response {
				return slowly(r, runs.Add(1))
			},
			options: func(options *laravel.Options) {
				options.Env = config.NewEnv(map[string]string{
					"APP_ENV": "testing", "APP_KEY": options.Config.App.Key,
					"REDIS_URL": url, "CACHE_STORE": "redis", "CACHE_PREFIX": prefix,
				})
				options.Config = nil
			},
		})
	}
	servers := []*app{server(), server()}
	var all sync.WaitGroup
	for i := range 30 {
		all.Go(func() {
			got, err := servers[i%2].try(key("race"), asJSON(`{}`))
			if err != nil || got.status != 201 || got.body != `{"run":1}` {
				t.Errorf("got %d %s, %v", got.status, got.body, err)
			}
		})
	}
	all.Wait()
	if runs.Load() != 1 {
		t.Fatalf("the handler ran %d times", runs.Load())
	}
	for _, a := range servers {
		a.assertNothingReported()
	}
}

// leave sends a request and disconnects once the handler runs.
func (a *app) leave(entered <-chan struct{}, changes ...change) {
	a.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		res, err := http.DefaultClient.Do(a.request(changes...).WithContext(ctx))
		if err == nil {
			res.Body.Close()
		}
		done <- err
	}()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		a.t.Fatalf("the client got %v, want to have left", err)
	}
}

func TestARequestWhoseClientLeftIsFinishedAndStored(t *testing.T) {
	t.Parallel()
	g := newGate()
	gone := make(chan struct{}, 10)
	watch := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		context.AfterFunc(r, func() { gone <- struct{}{} })

		return next(r)
	})
	a := start(t, setup{middleware: []web.Middleware{watch, idempotency.Middleware{}}, handler: func(r *web.Request, run int64) *web.Response {
		res := g.handle(r, run)
		if err := r.Err(); err != nil {
			return web.Fail(fmt.Errorf("cut off: %w", err))
		}

		return res
	}})
	a.leave(g.entered, key("k"))
	<-gone
	a.send(key("k")).wantStatus(409)
	close(g.open)
	within(t, 5*time.Second, "the stored response", func() bool {
		got, err := a.try(key("k"))

		return err == nil && got.status == 201 && got.body == `{"run":1}` && got.header.Get("Idempotency-Replayed") == "k"
	})
	a.assertRuns(1)
	a.assertNothingReported()
}

func TestAHandlerHasTheLockTTLOnceItsClientLeft(t *testing.T) {
	t.Parallel()
	entered, ended := make(chan struct{}, 1), make(chan error, 1)
	a := start(t, setup{
		configure: func(cfg *idempotency.Config) { cfg.LockTTL = time.Second },
		handler: func(r *web.Request, _ int64) *web.Response {
			entered <- struct{}{}
			began := time.Now()
			select {
			case <-r.Done():
				if took := time.Since(began); took < 900*time.Millisecond {
					ended <- fmt.Errorf("cut off after %s", took)
				} else {
					ended <- nil
				}
			case <-time.After(10 * time.Second):
				ended <- errors.New("never cut off")
			}

			return web.Text("late")
		},
	})
	a.leave(entered, key("k"))
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
}

func TestARouteTimeoutStillEndsTheHandler(t *testing.T) {
	t.Parallel()
	ended := make(chan error, 1)
	a := start(t, setup{timeout: 200 * time.Millisecond, handler: func(r *web.Request, _ int64) *web.Response {
		select {
		case <-r.Done():
			ended <- context.Cause(r)
		case <-time.After(10 * time.Second):
			ended <- nil
		}

		return web.Text("late")
	}})
	a.send(key("k")).wantStatus(503)
	if cause := <-ended; cause == nil || !strings.Contains(cause.Error(), "took longer than") {
		t.Fatalf("the handler ended with %v", cause)
	}
}

func TestAStreamFollowsItsClientsConnection(t *testing.T) {
	t.Parallel()
	entered, ended := make(chan struct{}, 1), make(chan bool, 1)
	a := start(t, setup{handler: func(r *web.Request, _ int64) *web.Response {
		return web.Stream(func(w io.Writer) error {
			if r.Err() != nil {
				return r.Err()
			}
			io.WriteString(w, "begin")
			entered <- struct{}{}
			select {
			case <-r.Done():
				ended <- true
			case <-time.After(10 * time.Second):
				ended <- false
			}

			return nil
		})
	}})
	ctx, cancel := context.WithCancel(context.Background())
	res, err := http.DefaultClient.Do(a.request(key("k")).WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	<-entered
	cancel()
	if !<-ended {
		t.Fatal("the stream went on although its client left")
	}
}

func TestASlowHandlerKeepsItsLock(t *testing.T) {
	t.Parallel()
	g := newGate()
	a := start(t, setup{handler: g.handle, configure: func(cfg *idempotency.Config) { cfg.LockTTL = time.Second }})
	first := a.background(key("k"))
	<-g.entered
	for end := time.Now().Add(2500 * time.Millisecond); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		a.send(key("k")).wantStatus(409)
	}
	close(g.open)
	(<-first).want(201, `{"run":1}`)
	a.assertRuns(1)
	a.assertNothingReported()
}

func TestTheLockIsReleasedAfterAnUnstoredResponseAndAnAbortedOne(t *testing.T) {
	t.Parallel()
	a := start(t, setup{
		// Laravel Go runs a route with a timeout in a goroutine of its own,
		// where http.ErrAbortHandler would end the whole process.
		timeout:   -1,
		configure: func(cfg *idempotency.Config) { cfg.Statuses.ServerError = false },
		handler: func(_ *web.Request, run int64) *web.Response {
			switch run {
			case 1:
				return web.Abort(500)
			case 2:
				panic(http.ErrAbortHandler)
			}

			return web.Text("ok")
		},
	})
	a.send(key("k")).wantStatus(500)
	// Go's client repeats a request with an Idempotency-Key by itself when a
	// reused connection breaks, so the aborted one may already have an answer.
	a.try(key("k"))
	a.send(key("k")).want(200, "ok")
	a.assertRuns(3)
}

func TestALostLockIsReported(t *testing.T) {
	t.Parallel()
	store := &faultyStore{MemoryStore: cache.NewMemoryStore()}
	var calls atomic.Int64
	store.acquire = func(string) (bool, error, bool) {
		return false, nil, calls.Add(1) == 2
	}
	g := newGate()
	a := start(t, setup{store: store, handler: g.handle, configure: func(cfg *idempotency.Config) { cfg.LockTTL = time.Second }})
	first := a.background(key("k"))
	<-g.entered
	time.Sleep(900 * time.Millisecond)
	close(g.open)
	<-first
	a.assertReported(idempotency.ErrLockLost)
	if calls.Load() != 2 {
		t.Fatalf("the lock was renewed %d times after it was lost", calls.Load()-2)
	}
}

func TestAFailedRenewalIsReportedAndTriedAgain(t *testing.T) {
	t.Parallel()
	store, down := &faultyStore{MemoryStore: cache.NewMemoryStore()}, errors.New("store down")
	var calls atomic.Int64
	store.acquire = func(string) (bool, error, bool) { return false, down, calls.Add(1) == 2 }
	g := newGate()
	a := start(t, setup{store: store, handler: g.handle, configure: func(cfg *idempotency.Config) { cfg.LockTTL = time.Second }})
	first := a.background(key("k"))
	<-g.entered
	within(t, 5*time.Second, "another renewal", func() bool { return calls.Load() >= 3 })
	close(g.open)
	(<-first).wantStatus(201)
	a.assertReported(down)
}

func TestAStoreThatIsDownRefusesTheRequest(t *testing.T) {
	t.Parallel()
	down := errors.New("store down")
	reading := start(t, setup{store: &faultyStore{MemoryStore: cache.NewMemoryStore(), get: func() error { return down }}})
	reading.send(key("k")).wantStatus(500)
	reading.assertRuns(0)
	reading.assertReported(down)

	locking := start(t, setup{store: &faultyStore{MemoryStore: cache.NewMemoryStore(), acquire: func(string) (bool, error, bool) { return false, down, true }}})
	locking.send(key("k")).wantStatus(500)
	locking.assertRuns(0)
	locking.assertReported(down)
}

func TestAResponseTooLargeToStoreStillMarksTheRequestDone(t *testing.T) {
	t.Parallel()
	full := errors.New("value too large")
	store := &faultyStore{MemoryStore: cache.NewMemoryStore(), put: func(value []byte) error {
		if len(value) > 500 {
			return full
		}

		return nil
	}}
	large := strings.Repeat("a", 1000)
	a := start(t, setup{store: store, handler: func(*web.Request, int64) *web.Response { return web.Text(large) }})
	a.send(key("k")).want(200, large)
	a.assertReported(full)
	a.assertReported(idempotency.ErrNotStored)
	a.send(key("k")).want(409, `{"message":"This request was already processed, but its response can't be sent again."}`)
	a.assertRuns(1)
}

func TestARequestThatCouldntBeStoredKeepsItsLock(t *testing.T) {
	t.Parallel()
	store := &faultyStore{MemoryStore: cache.NewMemoryStore(), put: func([]byte) error { return errors.New("store down") }}
	a := start(t, setup{store: store, configure: func(cfg *idempotency.Config) { cfg.LockTTL = time.Second }})
	a.send(key("k")).wantStatus(201)
	a.send(key("k")).wantStatus(409)
	a.assertReported(idempotency.ErrNotStored)
	a.assertRuns(1)
	within(t, 5*time.Second, "the lock's end", func() bool {
		got, err := a.try(key("k"))

		return err == nil && got.status == 201
	})
}

func TestAFailedReleaseIsReportedAndTheResponseSent(t *testing.T) {
	t.Parallel()
	down := errors.New("store down")
	a := start(t, setup{store: &faultyStore{MemoryStore: cache.NewMemoryStore(), release: func() error { return down }}})
	a.send(key("k")).wantStatus(201)
	a.assertReported(down)
}

func TestAStoredValueFromAnotherVersionFailsTheRepeat(t *testing.T) {
	t.Parallel()
	store := &faultyStore{MemoryStore: cache.NewMemoryStore()}
	name := ""
	a := start(t, setup{store: spy{store, &name}})
	a.send(key("k")).wantStatus(201)
	for _, value := range []string{`{"version":99,"fingerprint":"x","status":200}`, `{"version":1,"status":200}`, `{"version":1,"fingerprint":"x","status":99}`, `[]`} {
		if err := store.MemoryStore.Put(t.Context(), name, []byte(value), time.Hour); err != nil {
			t.Fatal(err)
		}
		a.send(key("k")).wantStatus(500)
	}
	a.assertRuns(1)
}

// spy remembers the name of the last stored value.
type spy struct {
	*faultyStore
	name *string
}

func (s spy) Put(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	*s.name = key

	return s.faultyStore.Put(ctx, key, value, ttl)
}

func TestTheKeyExpiresWithTheTTL(t *testing.T) {
	t.Parallel()
	a := start(t, setup{configure: func(cfg *idempotency.Config) { cfg.TTL = 300 * time.Millisecond }})
	a.send(key("k")).want(201, `{"run":1}`)
	a.send(key("k")).want(201, `{"run":1}`)
	time.Sleep(350 * time.Millisecond)
	a.send(key("k")).want(201, `{"run":2}`).replayed("")
}

func options(env map[string]string, configure ...func(cfg *idempotency.Config)) (laravel.Options, *idempotency.Idempotency) {
	pkg := idempotency.New(configure...)
	vars := map[string]string{"APP_ENV": "testing", "APP_KEY": laraveltest.Config().App.Key}
	for name, value := range env {
		vars[name] = value
	}

	return laravel.Options{Env: config.NewEnv(vars), Packages: []laravel.Package{pkg}}, pkg
}

func TestTheSettingsComeFromTheEnvironment(t *testing.T) {
	t.Parallel()
	boot := func(env map[string]string, configure ...func(cfg *idempotency.Config)) idempotency.Config {
		t.Helper()
		given, pkg := options(env, configure...)
		application, err := laravel.New(given)
		if err != nil {
			t.Fatal(err)
		}
		defer application.Close()

		return pkg.Config()
	}
	all := idempotency.Statuses{Success: true, Redirection: true, ClientError: true, ServerError: true}
	same := func(got, want idempotency.Config) {
		t.Helper()
		if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", want) {
			t.Fatalf("got  %+v\nwant %+v", got, want)
		}
	}
	same(boot(nil), idempotency.Config{
		TTL: 24 * time.Hour, Header: "Idempotency-Key", Input: "_idempotency_key", Methods: []string{"POST", "PUT", "PATCH", "DELETE"},
		Scope: "user", OnDuplicate: "replay", InFlight: "reject", WaitTimeout: 2 * time.Second, LockTTL: 30 * time.Second, Statuses: all,
	})
	same(boot(map[string]string{
		"IDEMPOTENCY_CACHE_DURATION": "60", "IDEMPOTENCY_CACHE_STORE": "Memory", "IDEMPOTENCY_HEADER": "X-Key", "IDEMPOTENCY_INPUT": "key",
		"IDEMPOTENCY_IGNORE_EMPTY_KEY": "true", "IDEMPOTENCY_SCOPE": "ip", "IDEMPOTENCY_ON_DUPLICATE": "exception",
		"IDEMPOTENCY_ON_IN_FLIGHT": "wait", "IDEMPOTENCY_WAIT_TIMEOUT": "5", "IDEMPOTENCY_LOCK_TTL": "40",
	}, func(cfg *idempotency.Config) { cfg.Methods = []string{"post"} }), idempotency.Config{
		TTL: time.Minute, Store: "memory", Header: "X-Key", Input: "key", IgnoreEmptyKey: true, Methods: []string{"POST"},
		Scope: "ip", OnDuplicate: "exception", InFlight: "wait", WaitTimeout: 5 * time.Second, LockTTL: 40 * time.Second, Statuses: all,
	})
}

func TestAWrongSettingStopsTheApplication(t *testing.T) {
	t.Parallel()
	for want, env := range map[string]map[string]string{
		"IDEMPOTENCY_CACHE_DURATION) must be positive": {"IDEMPOTENCY_CACHE_DURATION": "0"},
		"IDEMPOTENCY_LOCK_TTL) must be at least":       {"IDEMPOTENCY_LOCK_TTL": "0"},
		"IDEMPOTENCY_WAIT_TIMEOUT) can't be negative":  {"IDEMPOTENCY_WAIT_TIMEOUT": "-1"},
		`must be user, ip or global, not "team"`:       {"IDEMPOTENCY_SCOPE": "team"},
		`must be replay or exception, not "no"`:        {"IDEMPOTENCY_ON_DUPLICATE": "no"},
		`must be reject or wait, not "no"`:             {"IDEMPOTENCY_ON_IN_FLIGHT": "no"},
		"the discard cache store keeps nothing":        {"CACHE_STORE": "discard"},
		"the discard cache store keeps nothing, so":    {"IDEMPOTENCY_CACHE_STORE": "discard"},
	} {
		given, _ := options(env)
		if application, err := laravel.New(given); err == nil {
			application.Close()
			t.Errorf("%v started", env)
		} else if !strings.Contains(err.Error(), want) {
			t.Errorf("%v: got %v, want %q", env, err, want)
		}
	}
	for want, configure := range map[string]func(cfg *idempotency.Config){
		"lists no methods": func(cfg *idempotency.Config) { cfg.Methods = nil },
	} {
		given, _ := options(nil, configure)
		if _, err := laravel.New(given); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
}

func TestADiscardStoreSetInCodeIsRefused(t *testing.T) {
	t.Parallel()
	a := start(t, setup{store: cache.DiscardStore{}})
	a.send(key("k")).wantStatus(500)
	a.assertRuns(0)
	a.assertReported(idempotency.ErrMisconfigured)
}

func TestAStoreOfItsOwn(t *testing.T) {
	t.Parallel()
	own := cache.NewMemoryStore()
	a := start(t, setup{
		configure: func(cfg *idempotency.Config) { cfg.Store = "keys" },
		options:   func(options *laravel.Options) { options.CacheStores = map[string]cache.Store{"keys": own} },
	})
	a.send(key("k")).wantStatus(201)
	a.send(key("k")).replayed("k")
	if err := own.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.send(key("k")).replayed("")
}

func TestTheGlobalMiddlewareIsRefused(t *testing.T) {
	t.Parallel()
	a := start(t, setup{middleware: []web.Middleware{}, options: func(options *laravel.Options) {
		options.Middleware = func(m *laravel.Middleware, _ *config.Config) { m.Global.Append(idempotency.Middleware{}) }
	}})
	a.send(key("k")).wantStatus(500)
	a.assertRuns(0)
	a.assertReported(idempotency.ErrMisconfigured)
}
