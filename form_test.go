package idempotency_test

import (
	"context"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/middleware"
	"go.laravel.com/routing"
	"go.laravel.com/session"
	"go.laravel.com/web"

	idempotency "github.com/orhan17/laravel-idempotency-go"
)

const multipartForm = "multipart/form-data; boundary=b"

func parts(fields ...string) string {
	var b strings.Builder
	for i := 0; i < len(fields); i += 2 {
		b.WriteString("--b\r\nContent-Disposition: form-data; name=\"" + fields[i] + "\"\r\n\r\n" + fields[i+1] + "\r\n")
	}

	return b.String() + "--b--\r\n"
}

func TestAFormSendsItsKeyInAField(t *testing.T) {
	t.Parallel()
	for name, send := range map[string]func(key, amount string) change{
		"urlencoded": func(key, amount string) change {
			return body(form, url.Values{"_idempotency_key": {key}, "amount": {amount}}.Encode())
		},
		"multipart": func(key, amount string) change {
			return body(multipartForm, parts("_idempotency_key", key, "amount", amount))
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := start(t, setup{handler: func(r *web.Request, run int64) *web.Response {
				op, _ := idempotency.Current(r)
				input, err := r.Bind[struct {
					Amount string `json:"amount"`
				}]()
				if err != nil {
					return web.Fail(err)
				}

				return web.JSON([]any{run, op.Key, input.Amount})
			}})
			a.send(send("k", "5")).want(200, `[1,"k","5"]`).replayed("")
			a.send(send("k", "5")).want(200, `[1,"k","5"]`).replayed("k")
			a.send(send("k", "6")).wantStatus(422)
			a.send(send("l", "5")).want(200, `[2,"l","5"]`)
		})
	}
}

func TestTheHeaderWinsOverTheField(t *testing.T) {
	t.Parallel()
	a := start(t, setup{})
	a.send(key("header"), body(form, "_idempotency_key=field")).want(201, `{"run":1}`)
	a.send(key("header"), body(form, "_idempotency_key=field")).replayed("header")
	a.send(key(""), body(form, "_idempotency_key=field")).want(201, `{"run":2}`)
}

func TestAFormsFieldIsCheckedLikeTheHeader(t *testing.T) {
	t.Parallel()
	a := start(t, setup{})
	for content, message := range map[string]string{
		"amount=5":               "The Idempotency-Key header or the _idempotency_key field is required.",
		"_idempotency_key=":      "The Idempotency-Key header or the _idempotency_key field is required.",
		"_idempotency_key[]=a":   "The idempotency key must be a single value.",
		"_idempotency_key=a%00b": "The idempotency key can't contain control characters.",
		"_idempotency_key=" + strings.Repeat("k", 256): "The idempotency key can't be longer than 255 bytes.",
	} {
		if got := a.send(body(form, content)); got.status != 400 || !strings.Contains(got.body, message) {
			t.Errorf("%.40s: got %d %s, want 400 %s", content, got.status, got.body, message)
		}
	}
	a.send(body(form, "_idempotency_key="+strings.Repeat("k", 255))).wantStatus(201)
	a.assertRuns(1)
}

func TestOnlyFormsAreAskedForTheField(t *testing.T) {
	t.Parallel()
	a := start(t, setup{})
	got := a.send(asJSON(`{"_idempotency_key":"k"}`)).wantStatus(400)
	if !strings.Contains(got.body, "The Idempotency-Key header is required.") {
		t.Fatalf("got %s", got.body)
	}

	off := start(t, setup{configure: func(cfg *idempotency.Config) { cfg.Input = "" }})
	off.send(body(form, "_idempotency_key=k")).wantStatus(400)
	if got := off.send(body(form, "=k")).wantStatus(400); !strings.Contains(got.body, "The Idempotency-Key header is required.") {
		t.Fatalf("got %s", got.body)
	}
	off.assertRuns(0)

	renamed := start(t, setup{configure: func(cfg *idempotency.Config) { cfg.Input = "once" }})
	renamed.send(body(form, "once=k")).wantStatus(201)
	renamed.send(body(form, "once=k")).replayed("k")
}

func TestAFormsCSRFTokenIsNotPartOfTheRequest(t *testing.T) {
	t.Parallel()
	a := start(t, setup{})
	a.send(key("k"), body(form, "_token=a&amount=5")).want(201, `{"run":1}`)
	a.send(key("k"), body(form, "_token=b&amount=5")).replayed("k")
	a.send(key("k"), body(form, "_token=b&amount=6")).wantStatus(422)
	a.send(key("m"), body(multipartForm, parts("_token", "a", "amount", "5"))).want(201, `{"run":2}`)
	a.send(key("m"), body(multipartForm, parts("_token", "b", "amount", "5"))).replayed("m")
	a.send(key("q"), path("/orders?_token=a")).want(201, `{"run":3}`)
	a.send(key("q"), path("/orders?_token=b")).wantStatus(422)
}

func TestAWrongFieldNameStopsTheApplication(t *testing.T) {
	t.Parallel()
	given, _ := options(map[string]string{"IDEMPOTENCY_INPUT": "order[key]"})
	if _, err := laravel.New(given); err == nil || !strings.Contains(err.Error(), "IDEMPOTENCY_INPUT") {
		t.Fatalf("got %v", err)
	}
}

// page renders content as a view of an application with a session, whose
// /pay route the README's form posts to.
func page(t *testing.T, content string, s setup) *app {
	t.Helper()
	s.options = func(o *laravel.Options) {
		o.Views = fstest.MapFS{"pay.html": {Data: []byte(content)}}
		o.Routes = laravel.Routes{Bare: func(route *routing.Router, _ *config.Config) {
			route = route.Middleware(middleware.StartSession{Store: session.NewMemoryStore(time.Hour)}, middleware.ValidateCSRFToken{})
			route.Get("/form", func(*web.Request) *web.Response { return web.View("pay", nil) })
			route.Middleware(idempotency.Middleware{InFlight: idempotency.Wait}).
				Post("/pay", func(r *web.Request) *web.Response { return s.handler(r, 0) })
		}}
	}

	return start(t, s)
}

var hidden = regexp.MustCompile(`name="([^"]+)" value="([^"]*)"`)

func TestADoubleClickedFormPaysOnce(t *testing.T) {
	t.Parallel()
	started, runs := make(chan struct{}, 9), make(chan struct{}, 9)
	a := page(t, `<form method="post" action="/pay">{{csrfField}}{{idempotencyField}}</form>`, setup{
		handler: func(r *web.Request, _ int64) *web.Response {
			runs <- struct{}{}
			started <- struct{}{}
			select {
			case <-r.Done():
				return web.Fail(r.Err())
			case <-time.After(300 * time.Millisecond):
			}

			return web.Redirect("/paid")
		},
	})
	jar, _ := cookiejar.New(nil)
	browser := http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	open := func() url.Values {
		t.Helper()
		res, err := browser.Get(a.url + "/form")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		content, _ := io.ReadAll(res.Body)
		fields := url.Values{"amount": {"5"}}
		for _, m := range hidden.FindAllStringSubmatch(string(content), -1) {
			fields.Set(m[1], html.UnescapeString(m[2]))
		}
		if len(fields) != 3 || len(fields.Get("_idempotency_key")) < 26 {
			t.Fatalf("the page is %s", content)
		}

		return fields
	}
	submit := func(ctx context.Context, fields url.Values) (*http.Response, error) {
		r, _ := http.NewRequestWithContext(ctx, "POST", a.url+"/pay", strings.NewReader(fields.Encode()))
		r.Header.Set("Content-Type", form)
		res, err := browser.Do(r)
		if err == nil {
			res.Body.Close()
		}

		return res, err
	}

	fields := open()
	ctx, leave := context.WithCancel(t.Context())
	go func() {
		<-started
		leave() // The browser drops the first request for the second click's.
	}()
	if _, err := submit(ctx, fields); err == nil {
		t.Fatal("the first request wasn't dropped")
	}
	res, err := submit(t.Context(), fields)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 302 || res.Header.Get("Location") != "/paid" || res.Header.Get("Idempotency-Replayed") == "" {
		t.Fatalf("the second click got %d %v", res.StatusCode, res.Header)
	}
	if len(runs) != 1 {
		t.Fatalf("paid %d times", len(runs))
	}
	if again := open(); again.Get("_idempotency_key") == fields.Get("_idempotency_key") {
		t.Fatal("a new page has the old key")
	}
}

func TestTheFieldTakesAKey(t *testing.T) {
	t.Parallel()
	open := func(content string, configure func(cfg *idempotency.Config)) answer {
		a := page(t, content, setup{configure: configure})

		return a.send(method("GET"), path("/form"))
	}
	open(`{{idempotencyField "a\"b"}}`, nil).
		want(200, `<input type="hidden" name="_idempotency_key" value="a&#34;b" autocomplete="off">`)
	open(`{{idempotencyField "k"}}`, func(cfg *idempotency.Config) { cfg.Input = `o"nce` }).
		want(200, `<input type="hidden" name="o&#34;nce" value="k" autocomplete="off">`)
	open(`{{idempotencyField ""}}`, nil).wantStatus(500)
	open(`{{idempotencyField "a" "b"}}`, nil).wantStatus(500)
	open(`{{idempotencyField}}`, func(cfg *idempotency.Config) { cfg.Input = "" }).wantStatus(500)
}

func TestAMemoryStoreInProductionIsReportedOnce(t *testing.T) {
	t.Parallel()
	in := func(env config.Environment, store cache.Store, configured string) int {
		a := start(t, setup{
			store:     store,
			configure: func(cfg *idempotency.Config) { cfg.Store = configured },
			options:   func(o *laravel.Options) { o.Config.App.Env = env },
		})
		local := func(r *http.Request) { r.Host = "localhost" } // Production trusts only APP_URL's host.
		a.send(local, method("GET")).wantStatus(201)
		a.assertNothingReported()
		a.send(local, key("a")).wantStatus(201)
		a.send(local, key("b")).wantStatus(201)
		a.mu.Lock()
		reported := len(a.reported)
		a.mu.Unlock()
		if reported > 0 {
			a.assertReported(idempotency.ErrLocalStore)
		}

		return reported
	}
	if got := in(config.Production, nil, ""); got != 1 {
		t.Errorf("production: reported %d times", got)
	}
	if got := in(config.Testing, nil, ""); got != 0 {
		t.Errorf("testing: reported %d times", got)
	}
	if got := in(config.Production, nil, "memory"); got != 0 {
		t.Errorf("a chosen memory store: reported %d times", got)
	}
	if got := in(config.Production, &faultyStore{MemoryStore: cache.NewMemoryStore()}, ""); got != 0 {
		t.Errorf("another store: reported %d times", got)
	}
}

func TestForgetLetsAKeyRunAgain(t *testing.T) {
	t.Parallel()
	shared := &faultyStore{MemoryStore: cache.NewMemoryStore()}
	run := func(store cache.Store, scope idempotency.Scope, args ...string) *laraveltest.CommandResult {
		return laraveltest.New(t, laravel.Options{
			Cache:    store,
			Packages: []laravel.Package{idempotency.New(func(cfg *idempotency.Config) { cfg.Scope = scope })},
		}).CommandArgs(append([]string{"idempotency:forget"}, args...))
	}
	a := start(t, setup{store: shared, middleware: signedIn})
	a.send(key("k"), user("1")).want(201, `{"run":1}`)
	a.send(key("k"), user("2")).want(201, `{"run":2}`)
	guests := start(t, setup{store: shared})
	guests.send(key("k")).want(201, `{"run":1}`)

	run(shared, "user", "--scope=user:3", "k").AssertFailed().AssertErrorOutputContains(`no response is stored for the key "k" of user:3`)
	run(shared, "user", "--scope=user:1", "k").AssertSuccessful()
	a.send(key("k"), user("2")).replayed("k")
	a.send(key("k"), user("1")).want(201, `{"run":3}`)
	run(shared, "user", "--scope=ip:127.0.0.1", "k").AssertSuccessful()
	guests.send(key("k")).want(201, `{"run":2}`)

	for _, scope := range []string{"", "user", "user:", "team:1", "ip"} {
		run(shared, "user", "--scope="+scope, "k").AssertExitCode(2).AssertErrorOutputContains("--scope=user:ID")
	}
	run(shared, "user", "--scope=user:1").AssertExitCode(2)
	run(cache.NewMemoryStore(), "user", "--scope=user:1", "k").AssertFailed().AssertErrorOutputContains("the server's own memory")
}

func TestForgetKnowsTheGlobalScope(t *testing.T) {
	t.Parallel()
	store := cache.NewMemoryStore()
	global := func(cfg *idempotency.Config) { cfg.Scope = idempotency.ScopeGlobal }
	a := start(t, setup{store: store, configure: global})
	client := laraveltest.New(t, laravel.Options{Cache: store, Packages: []laravel.Package{idempotency.New(global)}})
	for i, args := range [][]string{{"k"}, {"--scope=global", "k"}, {"--scope=global:", "k"}} {
		a.send(key("k")).wantStatus(201).replayed("")
		a.assertRuns(int64(i + 1))
		client.CommandArgs(append([]string{"idempotency:forget"}, args...)).AssertSuccessful()
	}
}

func TestForgetReportsAStoreThatIsDown(t *testing.T) {
	t.Parallel()
	store := &faultyStore{MemoryStore: cache.NewMemoryStore(), get: func() error { return io.ErrUnexpectedEOF }}
	laraveltest.New(t, laravel.Options{Cache: store, Packages: []laravel.Package{idempotency.New()}}).
		CommandArgs([]string{"idempotency:forget", "--scope=user:1", "k"}).
		AssertFailed().AssertErrorOutputContains("looking for a stored response")
}
