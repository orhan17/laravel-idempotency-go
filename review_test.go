package idempotency_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/middleware"
	"go.laravel.com/model"
	"go.laravel.com/routing"
	"go.laravel.com/schema"
	"go.laravel.com/web"

	idempotency "github.com/orhan17/laravel-idempotency-go"
)

func TestAGroupAndItsRouteMayBothListTheMiddleware(t *testing.T) {
	t.Parallel()
	g := newGate()
	a := start(t, setup{
		middleware: []web.Middleware{
			auth.Via(byHeader),
			idempotency.Middleware{InFlight: idempotency.Wait, Scope: idempotency.ScopeGlobal},
			idempotency.Middleware{InFlight: idempotency.Reject},
			idempotency.Middleware{},
		},
		configure: wait,
		handler:   g.handle,
	})
	first := a.background(key("k"), user("1"))
	<-g.entered
	began := time.Now()
	a.send(key("k"), user("2")).wantStatus(409)
	if took := time.Since(began); took > 3*time.Second {
		t.Fatalf("the repeat waited %s, so the group's setting won over the route's", took)
	}
	close(g.open)
	(<-first).want(201, `{"run":1}`).replayed("")
	a.send(key("k"), user("2")).want(201, `{"run":1}`).replayed("k")
	a.assertRuns(1)
	a.assertNothingReported()
}

func TestAMiddlewareInsideAnotherOnesHandlerLetsTheRequestThrough(t *testing.T) {
	t.Parallel()
	hidden := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		return idempotency.Middleware{}.Handle(r, next)
	})
	a := start(t, setup{middleware: []web.Middleware{idempotency.Middleware{}, hidden}})
	a.send(key("k")).want(201, `{"run":1}`).replayed("")
	a.send(key("k")).want(201, `{"run":1}`).replayed("k")
}

func TestAuthenticationBetweenTwoListingsIsAllowed(t *testing.T) {
	t.Parallel()
	a := start(t, setup{middleware: []web.Middleware{idempotency.Middleware{}, auth.Via(byHeader), idempotency.Middleware{}}})
	a.send(key("k")).wantStatus(401)
	a.send(key("k"), user("1")).want(201, `{"run":1}`)
	a.send(key("k"), user("2")).want(201, `{"run":2}`)
}

func TestChecksOfTheSenderAfterTheMiddlewareAreRefused(t *testing.T) {
	t.Parallel()
	for name, guard := range map[string]web.Middleware{
		"signature": middleware.ValidateSignature{},
		"csrf":      middleware.ValidateCSRFToken{},
	} {
		a := start(t, setup{middleware: []web.Middleware{idempotency.Middleware{}, guard}})
		if got := a.send(key("k")); got.status != 500 {
			t.Errorf("%s: got %d", name, got.status)
		}
		a.assertReported(idempotency.ErrMisconfigured)
	}
}

func TestAFailoverStoreIsRefused(t *testing.T) {
	t.Parallel()
	given, _ := options(map[string]string{"CACHE_STORE": "failover", "CACHE_FAILOVER_STORES": "memory"})
	if _, err := laravel.New(given); err == nil || !strings.Contains(err.Error(), "failover cache store") {
		t.Fatalf("got %v", err)
	}
	a := start(t, setup{store: cache.NewFailoverStore(cache.NewMemoryStore())})
	a.send(key("k")).wantStatus(500)
	a.assertRuns(0)
	a.assertReported(idempotency.ErrMisconfigured)
}

func TestAStandardHandlerIsRefused(t *testing.T) {
	t.Parallel()
	a := start(t, setup{routes: func(route *routing.Router) {
		route.Handle("POST /std", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("ran") }))
	}})
	a.send(path("/std"), key("k")).wantStatus(500)
	a.assertReported(idempotency.ErrMisconfigured)
}

func TestACutOffHandlersErrorIsNotStored(t *testing.T) {
	t.Parallel()
	a := start(t, setup{timeout: 200 * time.Millisecond, handler: func(r *web.Request, run int64) *web.Response {
		if run == 1 {
			<-r.Done()

			return web.Fail(r.Err())
		}

		return web.Text("second")
	}})
	a.send(key("k")).wantStatus(503)
	within(t, 5*time.Second, "the second run", func() bool {
		got, err := a.try(key("k"))

		return err == nil && got.status == 200 && got.header.Get("Idempotency-Replayed") == ""
	})
	a.assertRuns(2)
}

func TestACutOffHandlersSuccessIsStored(t *testing.T) {
	t.Parallel()
	a := start(t, setup{timeout: 200 * time.Millisecond, handler: func(r *web.Request, _ int64) *web.Response {
		<-r.Done()

		return web.Text("made it")
	}})
	a.send(key("k")).wantStatus(503)
	within(t, 5*time.Second, "the stored response", func() bool {
		got, err := a.try(key("k"))

		return err == nil && got.body == "made it" && got.header.Get("Idempotency-Replayed") == "k"
	})
	a.assertRuns(1)
}

func TestTheServersShutdownEndsTheHandler(t *testing.T) {
	t.Parallel()
	entered, stop := make(chan struct{}, 1), make(chan struct{})
	shutdown := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		ctx, cancel := context.WithCancelCause(r.Context())
		defer cancel(nil)
		go func() { <-stop; cancel(web.ErrShutdown) }()

		return next(r.WithContext(ctx))
	})
	causes := make(chan error, 1)
	a := start(t, setup{middleware: []web.Middleware{shutdown, idempotency.Middleware{}}, handler: func(r *web.Request, _ int64) *web.Response {
		entered <- struct{}{}
		select {
		case <-r.Done():
		case <-time.After(10 * time.Second):
		}
		causes <- context.Cause(r)

		return web.Fail(r.Err())
	}})
	first := a.background(key("k"))
	<-entered
	close(stop)
	if cause := <-causes; cause != web.ErrShutdown {
		t.Fatalf("the handler ended with %v", cause)
	}
	(<-first).wantStatus(503)
}

func TestAfterItsClientLeftAHandlerOutlivesTheRoutesTimeout(t *testing.T) {
	t.Parallel()
	g := newGate()
	a := start(t, setup{timeout: 300 * time.Millisecond, handler: func(r *web.Request, run int64) *web.Response {
		res := g.handle(r, run)
		if r.Err() != nil {
			return web.Fail(r.Err())
		}

		return res
	}})
	a.leave(g.entered, key("k"))
	time.Sleep(600 * time.Millisecond)
	close(g.open)
	within(t, 5*time.Second, "the stored response", func() bool {
		got, err := a.try(key("k"))

		return err == nil && got.status == 201
	})
	a.assertRuns(1)
}

func TestAStreamWhoseClientLeftBeforeItIsEndedAtOnce(t *testing.T) {
	t.Parallel()
	g := newGate()
	gone, ended := make(chan struct{}), make(chan error, 1)
	watch := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		context.AfterFunc(r, func() { close(gone) })

		return next(r)
	})
	a := start(t, setup{middleware: []web.Middleware{watch, idempotency.Middleware{}}, handler: func(r *web.Request, run int64) *web.Response {
		g.handle(r, run)

		return web.Stream(func(io.Writer) error {
			ended <- r.Err()

			return nil
		})
	}})
	a.leave(g.entered, key("k"))
	<-gone
	close(g.open)
	if err := <-ended; err == nil {
		t.Fatal("the stream began for a client that had left")
	}
}

func TestAResponseIsStoredByAStoreThatHeedsCancellation(t *testing.T) {
	t.Parallel()
	g := newGate()
	gone := make(chan struct{}, 9)
	watch := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		context.AfterFunc(r, func() { gone <- struct{}{} })

		return next(r)
	})
	a := start(t, setup{
		store:      &faultyStore{MemoryStore: cache.NewMemoryStore()},
		middleware: []web.Middleware{watch, idempotency.Middleware{}},
		handler:    g.handle,
	})
	a.leave(g.entered, key("k"))
	<-gone
	close(g.open)
	within(t, 5*time.Second, "the stored response", func() bool {
		got, err := a.try(key("k"))

		return err == nil && got.header.Get("Idempotency-Replayed") == "k"
	})
	a.assertNothingReported()
}

// The first request finishes between the second one's look for its response
// and the lock.
func TestAResponseStoredJustBeforeTheLockIsFound(t *testing.T) {
	t.Parallel()
	store := &faultyStore{MemoryStore: cache.NewMemoryStore()}
	a := start(t, setup{store: store})
	var calls atomic.Int64
	store.acquire = func(string) (bool, error, bool) {
		if calls.Add(1) == 1 {
			a.send(key("k")).want(201, `{"run":1}`)
		}

		return false, nil, false
	}
	a.send(key("k")).want(201, `{"run":1}`).replayed("k")
	a.assertRuns(1)
}

func TestARenewalUnderWayDoesntTakeTheLockBack(t *testing.T) {
	t.Parallel()
	store := &faultyStore{MemoryStore: cache.NewMemoryStore()}
	renewing := make(chan struct{})
	var calls atomic.Int64
	store.acquire = func(string) (bool, error, bool) {
		if calls.Add(1) == 2 {
			close(renewing)
			time.Sleep(200 * time.Millisecond)
		}

		return false, nil, false
	}
	a := start(t, setup{store: store,
		configure: func(cfg *idempotency.Config) { cfg.LockTTL, cfg.Statuses.Success = time.Second, false },
		handler: func(_ *web.Request, run int64) *web.Response {
			if run == 1 {
				<-renewing
			}

			return web.Text("ok")
		},
	})
	a.send(key("k")).wantStatus(200)
	time.Sleep(300 * time.Millisecond)
	a.send(key("k")).wantStatus(200)
	a.assertRuns(2)
}

func TestALockThatEndedAndWasFreeAgainIsReported(t *testing.T) {
	t.Parallel()
	store, down := &faultyStore{MemoryStore: cache.NewMemoryStore()}, errors.New("store down")
	var calls atomic.Int64
	store.acquire = func(string) (bool, error, bool) {
		n := calls.Add(1)

		return false, down, n >= 2 && n <= 4
	}
	g := newGate()
	a := start(t, setup{store: store, handler: g.handle, configure: func(cfg *idempotency.Config) { cfg.LockTTL = time.Second }})
	first := a.background(key("k"))
	<-g.entered
	within(t, 5*time.Second, "the renewal", func() bool { return calls.Load() >= 6 })
	close(g.open)
	<-first
	a.assertReported(idempotency.ErrLockLost)
}

func TestAHeaderThatIsntUTF8IsReplayed(t *testing.T) {
	t.Parallel()
	a := start(t, setup{handler: func(*web.Request, int64) *web.Response {
		return web.Text("ok").WithHeader("Content-Disposition", "attachment; filename=caf\xe9")
	}})
	a.send(key("k")).wantStatus(200)
	a.send(key("k")).want(200, "ok").replayed("k").wantHeader("Content-Disposition", "attachment; filename=caf\xe9")
	a.assertNothingReported()
}

func TestAChunkedBodySomethingElseReadIsRefused(t *testing.T) {
	t.Parallel()
	drain := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		io.Copy(io.Discard, r.Body)

		return next(r)
	})
	a := start(t, setup{middleware: []web.Middleware{drain, idempotency.Middleware{}}})
	a.send(key("k"), body("text/plain", "a"), func(r *http.Request) { r.ContentLength = -1 }).wantStatus(500)
	a.assertReported(idempotency.ErrMisconfigured)
}

func TestDeeplyNestedJSONIsNotSorted(t *testing.T) {
	t.Parallel()
	nested := func(depth int, inner string) string {
		return strings.Repeat(`{"b":1,"a":`, depth) + inner + strings.Repeat("}", depth)
	}
	a := start(t, setup{})
	a.send(key("shallow"), asJSON(nested(63, `{"x":1,"y":2}`))).wantStatus(201)
	a.send(key("shallow"), asJSON(nested(63, `{"y":2,"x":1}`))).replayed("shallow")

	// Laravel refuses the nesting itself, after the middleware.
	a.send(key("deep"), asJSON(nested(64, `{"x":1,"y":2}`))).wantStatus(400)
	a.send(key("deep"), asJSON(nested(64, `{"x":1,"y":2}`))).wantStatus(400).replayed("deep")
	a.send(key("deep"), asJSON(nested(64, `{"y":2,"x":1}`))).wantStatus(422)
}

func TestAHeaderNameThatCantBeSentStopsTheApplication(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"Idempotency Key", "", "Ключ", "a:b"} {
		given, _ := options(nil, func(cfg *idempotency.Config) { cfg.Header = name })
		if _, err := laravel.New(given); err == nil || !strings.Contains(err.Error(), "must be a header's name") {
			t.Errorf("%q: got %v", name, err)
		}
	}
}

// Payment is the README's payment.
type Payment struct {
	ID        int64     `json:"id"`
	Amount    int64     `json:"amount"`
	Operation *string   `json:"-"`
	CreatedAt time.Time `json:"-"`
	UpdatedAt time.Time `json:"-"`
}

func createPayments(ctx context.Context) error {
	return schema.Create(ctx, "payments", func(table *schema.Blueprint) {
		table.ID()
		table.BigInteger("amount")
		table.String("operation").Nullable().Unique()
		table.Timestamps()
	})
}

// storePayment is the README's handler.
func storePayment(r *web.Request) *web.Response {
	form, err := r.Bind[struct {
		Amount int64 `json:"amount"`
	}]()
	if err != nil {
		return web.Fail(err)
	}

	payment := Payment{Amount: form.Amount}
	op, protected := idempotency.Current(r)
	if protected {
		payment.Operation = new(op.Scope + "|" + op.Key)
	}

	err = model.Create(r, &payment)
	if protected && db.IsUniqueViolation(err) {
		// A crashed attempt already made this payment.
		payment, err = model.Query[Payment]().Where("operation", "=", *payment.Operation).First(r)
	}
	if err != nil {
		return web.Fail(err)
	}

	return web.Created(payment)
}

// paymentApp runs inside RefreshDatabase's transaction, as an application's
// tests do.
func paymentApp(t *testing.T, routes func(route *routing.Router)) *laraveltest.Client {
	return laraveltest.New(t, laravel.Options{
		Drivers:    []db.Driver{sqlite.Driver},
		Packages:   []laravel.Package{idempotency.New(func(cfg *idempotency.Config) { cfg.IgnoreEmptyKey = true })},
		Migrations: []db.Migration{{Name: "0001_payments", Run: createPayments}},
		Routes:     laravel.Routes{API: func(route *routing.Router, _ *config.Config) { routes(route) }},
	}, laraveltest.Env(map[string]string{"DATABASE_URL": "sqlite::memory:"}), laraveltest.RefreshDatabase)
}

func TestTheReadmesUniqueIndexSurvivesACrash(t *testing.T) {
	t.Parallel()
	client := paymentApp(t, func(route *routing.Router) {
		route.Middleware(idempotency.Middleware{}).Post("/payments", storePayment)
	})
	keyed := client.WithHeader("Idempotency-Key", "k")
	keyed.PostJSON("/api/payments", map[string]int{"amount": 10}).AssertCreated().AssertJSONPath("id", 1)
	keyed.PostJSON("/api/payments", map[string]int{"amount": 10}).AssertCreated().AssertHeader("Idempotency-Replayed", "k")

	// The response is lost, as when the server crashes before storing it.
	if err := cache.Flush(client.Context()); err != nil {
		t.Fatal(err)
	}
	keyed.PostJSON("/api/payments", map[string]int{"amount": 10}).AssertCreated().AssertJSONPath("id", 1).AssertHeaderMissing("Idempotency-Replayed")
	client.AssertDatabaseCount("payments", 1)

	// Requests without a key don't collide.
	client.PostJSON("/api/payments", map[string]int{"amount": 5}).AssertCreated()
	client.PostJSON("/api/payments", map[string]int{"amount": 5}).AssertCreated()
	client.AssertDatabaseCount("payments", 3)
}

func TestAnOuterTransactionIsRefused(t *testing.T) {
	t.Parallel()
	transaction := web.MiddlewareFunc(func(r *web.Request, next web.Next) (res *web.Response) {
		db.Transaction(r, func(ctx context.Context) error {
			res = next(r.WithContext(ctx))

			return nil
		})

		return res
	})
	client := paymentApp(t, func(route *routing.Router) {
		route.Middleware(transaction, idempotency.Middleware{}).Post("/outer", storePayment)
		route.Middleware(idempotency.Middleware{}, transaction).Post("/inner", storePayment)
	}).WithHeader
	client("Idempotency-Key", "k").PostJSON("/api/outer", map[string]int{"amount": 1}).AssertInternalServerError().AssertReported(idempotency.ErrMisconfigured)
	client("Idempotency-Key", "k").PostJSON("/api/inner", map[string]int{"amount": 1}).AssertCreated()
}

// The README's Config.User, on a route without authentication.
func TestTheReadmesUserFunctionServesGuests(t *testing.T) {
	t.Parallel()
	configure := func(cfg *idempotency.Config) { cfg.User = accountOf }
	bare := start(t, setup{configure: configure})
	bare.send(key("k")).wantStatus(201)
	bare.assertNothingReported()

	signed := start(t, setup{configure: configure, middleware: signedIn, handler: func(r *web.Request, _ int64) *web.Response {
		op, _ := idempotency.Current(r)

		return web.Text(op.Scope)
	}})
	signed.send(key("k"), user("7")).want(200, "user:7")
}

func accountOf(r *web.Request) (string, error) {
	if auth.ID(r) == "" {
		return "", nil
	}

	return r.User[User]().ID, nil
}
