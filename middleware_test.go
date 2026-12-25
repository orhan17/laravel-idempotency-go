package idempotency_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"go.laravel.com/auth"
	"go.laravel.com/cookie"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	idempotency "github.com/orhan17/laravel-idempotency-go"
)

func TestARepeatGetsTheStoredResponse(t *testing.T) {
	t.Parallel()
	a := start(t, setup{handler: func(r *web.Request, run int64) *web.Response {
		return web.Created(map[string]any{"run": run}).WithHeader("X-Order", "7").WithHeader("Location", "/orders/7")
	}})

	a.send(key("k1"), asJSON(`{"total":10}`)).want(201, `{"run":1}`).replayed("")
	a.send(key("k1"), asJSON(`{"total":10}`)).want(201, `{"run":1}`).replayed("k1").
		wantHeader("X-Order", "7").wantHeader("Location", "/orders/7").wantHeader("Content-Type", "application/json")
	a.assertRuns(1)
	a.send(key("k2"), asJSON(`{"total":10}`)).want(201, `{"run":2}`)
	a.assertNothingReported()
}

func TestABinaryBodyIsReplayedByteForByte(t *testing.T) {
	t.Parallel()
	content := "\x00\xff\xfe\x80PNG\r\n"
	a := start(t, setup{handler: func(*web.Request, int64) *web.Response {
		return (&web.Response{Status: 200, Header: http.Header{"Content-Type": {"image/png"}}, Body: []byte(content)})
	}})
	a.send(key("k")).want(200, content)
	a.send(key("k")).want(200, content).replayed("k").wantHeader("Content-Type", "image/png")
}

func TestConnectionHeadersAndCookiesAreNotReplayed(t *testing.T) {
	t.Parallel()
	a := start(t, setup{handler: func(*web.Request, int64) *web.Response {
		res := web.Text("ok").WithCookie(cookie.New("seen", "yes", 0)).
			WithHeader("Set-Cookie", "raw=1").WithHeader("Date", "Mon, 01 Jan 2001 00:00:00 GMT").WithHeader("X-Request-Id", "first")
		res.Header.Add("Vary", "Accept")
		res.Header.Add("Vary", "Origin")

		return res
	}})
	first := a.send(key("k"))
	if len(first.header.Values("Set-Cookie")) != 2 {
		t.Fatalf("the first response lost its cookies: %v", first.header)
	}
	repeat := a.send(key("k")).want(200, "ok").replayed("k")
	if found := repeat.header.Values("Set-Cookie"); len(found) > 0 {
		t.Fatalf("the repeat got the cookies %v", found)
	}
	if strings.Contains(repeat.header.Get("Date"), "2001") || repeat.header.Get("X-Request-Id") == "first" {
		t.Fatalf("the repeat got the first response's own headers: %v", repeat.header)
	}
	if found := repeat.header.Values("Vary"); len(found) != 2 {
		t.Fatalf("Vary is %v, want both values", found)
	}
}

func TestOnlyTheConfiguredMethodsAreProtected(t *testing.T) {
	t.Parallel()
	a := start(t, setup{})
	for i, name := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		a.send(method(name), key(name)).wantStatus(201)
		a.send(method(name), key(name)).replayed(name)
		a.assertRuns(int64(i + 1))
	}
	a.send(method("GET")).wantStatus(201)
	a.send(method("GET"), key("g")).wantStatus(201)
	a.send(method("GET"), key("g")).replayed("")
	a.assertRuns(7)

	only := start(t, setup{configure: func(cfg *idempotency.Config) { cfg.Methods = []string{"put"} }})
	only.send().wantStatus(201)
	only.send(method("PUT")).wantStatus(400)
}

func TestTheKeyIsChecked(t *testing.T) {
	t.Parallel()
	a := start(t, setup{})
	a.send().want(400, `{"message":"The Idempotency-Key header is required."}`)
	a.send(key("")).wantStatus(400)
	a.send(key("   ")).wantStatus(400)
	a.send(key("\u00a0")).want(400, `{"message":"The idempotency key can't be blank."}`)
	a.send(header("Idempotency-Key", "a", "a")).want(400, `{"message":"The idempotency key can be sent only once."}`)
	a.send(key(strings.Repeat("k", 256))).want(400, `{"message":"The idempotency key can't be longer than 255 bytes."}`)
	a.assertRuns(0)
	a.send(key(strings.Repeat("k", 255))).wantStatus(201)
	a.assertNothingReported()

	// Go's server refuses a control character itself, but a handler tested
	// in memory gets it.
	tab := a.send(key("a\tb"))
	tab.want(400, `{"message":"The idempotency key can't contain control characters."}`)
}

func TestIgnoreEmptyKeyLetsARequestThroughUnprotected(t *testing.T) {
	t.Parallel()
	a := start(t, setup{configure: func(cfg *idempotency.Config) { cfg.IgnoreEmptyKey = true }})
	a.send().want(201, `{"run":1}`)
	a.send().want(201, `{"run":2}`)
	a.send(key("k")).want(201, `{"run":3}`)
	a.send(key("k")).want(201, `{"run":3}`)
}

func TestACustomHeader(t *testing.T) {
	t.Parallel()
	a := start(t, setup{configure: func(cfg *idempotency.Config) { cfg.Header = "x-request-key" }})
	a.send(key("k")).want(400, `{"message":"The x-request-key header is required."}`)
	a.send(header("X-Request-Key", "k")).wantStatus(201)
	a.send(header("X-Request-Key", "k")).replayed("k")
}

func TestUsersDontShareKeys(t *testing.T) {
	t.Parallel()
	a := start(t, setup{middleware: signedIn})
	a.send(key("k")).wantStatus(401)
	a.send(key("k"), user("1")).want(201, `{"run":1}`)
	a.send(key("k"), user("2")).want(201, `{"run":2}`)
	a.send(key("k"), user("1")).want(201, `{"run":1}`).replayed("k")
}

func TestScopes(t *testing.T) {
	t.Parallel()
	who := func(r *web.Request, _ int64) *web.Response {
		op, ok := idempotency.Current(r)
		if !ok {
			return web.Text("unprotected")
		}

		return web.Text(op.Scope + "|" + op.Key)
	}
	scoped := func(scope idempotency.Scope) setup {
		return setup{handler: who, middleware: signedIn, configure: func(cfg *idempotency.Config) { cfg.Scope = scope }}
	}

	a := start(t, scoped(idempotency.ScopeUser))
	a.send(key("k"), user("1")).want(200, "user:1|k")
	a.send(method("GET"), user("1")).want(200, "unprotected")

	a = start(t, scoped(idempotency.ScopeIP))
	a.send(key("k"), user("1")).want(200, "ip:127.0.0.1|k")
	a.send(key("k"), user("2")).want(200, "ip:127.0.0.1|k").replayed("k")

	a = start(t, scoped(idempotency.ScopeGlobal))
	a.send(key("k"), user("1")).want(200, "global:|k")
	a.send(key("k"), user("2")).replayed("k")

	guests := start(t, setup{handler: who})
	guests.send(key("k")).want(200, "ip:127.0.0.1|k")

	failed := errors.New("no account")
	custom := start(t, setup{handler: who, middleware: signedIn, configure: func(cfg *idempotency.Config) {
		cfg.User = func(r *web.Request) (string, error) {
			switch auth.ID(r) {
			case "broken":
				return "", failed
			case "none":
				return "", nil
			}

			return "account-9", nil
		}
	}})
	custom.send(key("k"), user("1")).want(200, "user:account-9|k")
	custom.send(key("k"), user("2")).want(200, "user:account-9|k").replayed("k")
	custom.send(key("k"), user("none")).want(200, "ip:127.0.0.1|k")
	custom.send(key("k"), user("broken")).wantStatus(500)
	custom.assertReported(failed)
}

func TestARouteOverridesTheScope(t *testing.T) {
	t.Parallel()
	a := start(t, setup{middleware: []web.Middleware{auth.Via(byHeader), idempotency.Middleware{Scope: idempotency.ScopeGlobal}}})
	a.send(key("k"), user("1")).wantStatus(201)
	a.send(key("k"), user("2")).replayed("k")

	wrong := start(t, setup{middleware: []web.Middleware{idempotency.Middleware{Scope: "team"}}})
	wrong.send(key("k")).wantStatus(500)
	wrong.assertRuns(0)
	wrong.assertReported(idempotency.ErrMisconfigured)
}

func TestRefuseAnswersADuplicateWith409(t *testing.T) {
	t.Parallel()
	a := start(t, setup{configure: func(cfg *idempotency.Config) { cfg.OnDuplicate = idempotency.Refuse }})
	a.send(key("k")).wantStatus(201)
	a.send(key("k")).want(409, `{"message":"This request was already processed."}`).replayed("")
	a.send(key("k"), asJSON(`1`)).wantStatus(422)
	a.assertRuns(1)
	a.assertNothingReported()
}

func TestWhichStatusesAreStored(t *testing.T) {
	t.Parallel()
	respond := func(r *web.Request, _ int64) *web.Response {
		switch r.URL.Query().Get("s") {
		case "302":
			return web.Redirect("/elsewhere")
		case "404":
			return web.Abort(404)
		case "429":
			return web.Abort(429)
		case "500":
			return web.Fail(errors.New("boom"))
		case "panic":
			panic("boom")
		case "204":
			return web.NoContent()
		}

		return web.Text("ok")
	}
	statuses := map[string]int{"200": 200, "204": 204, "302": 302, "404": 404, "429": 429, "500": 500, "panic": 500}

	all := start(t, setup{handler: respond})
	for name, status := range statuses {
		all.send(key(name), path("/orders?s="+name)).wantStatus(status)
		repeat := all.send(key(name), path("/orders?s="+name)).wantStatus(status)
		if name == "429" {
			repeat.replayed("")
		} else {
			repeat.replayed(name)
		}
	}
	all.assertRuns(8)

	for name, forget := range map[string]func(s *idempotency.Statuses){
		"200": func(s *idempotency.Statuses) { s.Success = false },
		"302": func(s *idempotency.Statuses) { s.Redirection = false },
		"404": func(s *idempotency.Statuses) { s.ClientError = false },
		"500": func(s *idempotency.Statuses) { s.ServerError = false },
	} {
		some := start(t, setup{handler: respond, configure: func(cfg *idempotency.Config) { forget(&cfg.Statuses) }})
		for other, status := range map[string]int{"200": 200, "302": 302, "404": 404, "500": 500} {
			some.send(key(other), path("/orders?s="+other)).wantStatus(status)
			repeat := some.send(key(other), path("/orders?s="+other)).wantStatus(status)
			if other == name {
				repeat.replayed("")
			} else {
				repeat.replayed(other)
			}
		}
	}
}

func TestAStreamIsNotRunTwice(t *testing.T) {
	t.Parallel()
	license := absolute(t, "LICENSE.md")
	for name, respond := range map[string]web.Handler{
		"stream": func(*web.Request) *web.Response {
			return web.Stream(func(w io.Writer) error { _, err := io.WriteString(w, "part"); return err })
		},
		"file":     func(*web.Request) *web.Response { return web.File(license) },
		"standard": web.WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "std") })),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := start(t, setup{handler: func(r *web.Request, _ int64) *web.Response { return respond(r) }})
			if first := a.send(key("k")).wantStatus(200); first.body == "" {
				t.Fatal("the first response is empty")
			}
			a.send(key("k")).want(409, `{"message":"This request was already processed, but its response can't be sent again."}`)
			a.send(key("k"), asJSON("1")).wantStatus(422)
			a.assertRuns(1)
			a.assertNothingReported()
		})
	}
}

func TestAnEmptyResponseIsNotTakenForAStream(t *testing.T) {
	t.Parallel()
	a := start(t, setup{handler: func(*web.Request, int64) *web.Response { return web.Text("") }})
	a.send(key("k")).want(200, "")
	a.send(key("k")).want(200, "").replayed("k")
}

func TestAuthenticationAfterTheMiddlewareIsRefused(t *testing.T) {
	t.Parallel()
	a := start(t, setup{middleware: []web.Middleware{idempotency.Middleware{}, auth.Via(byHeader)}})
	a.send(key("k"), user("1")).wantStatus(500)
	a.assertRuns(0)
	a.assertReported(idempotency.ErrMisconfigured)

	// Middleware that isn't about users may follow.
	fine := start(t, setup{middleware: []web.Middleware{auth.Via(byHeader), idempotency.Middleware{}, web.HandlePrecognitiveRequests{}}})
	fine.send(key("k"), user("1")).wantStatus(201)
}

func TestALiveValidationRequestLeavesTheKeyAlone(t *testing.T) {
	t.Parallel()
	type order struct {
		Total int `json:"total" validate:"required"`
	}
	runs := 0
	a := start(t, setup{routes: func(route *routing.Router) {
		route.Post("/checked", func(r *web.Request) *web.Response {
			if _, err := r.Validate[order](); err != nil {
				return web.Fail(err)
			}
			runs++

			return web.Text("made")
		}).Precognitive()
	}})
	precognition := header("Precognition", "true")
	a.send(path("/checked"), precognition, asJSON(`{"total":1}`)).wantStatus(204)
	a.send(path("/checked"), precognition, key("k"), asJSON(`{"total":1}`)).wantStatus(204)
	a.send(path("/checked"), key("k"), asJSON(`{"total":1}`)).want(200, "made").replayed("")
	a.send(path("/checked"), key("k"), asJSON(`{"total":1}`)).want(200, "made").replayed("k")
	if runs != 1 {
		t.Fatalf("the order was made %d times", runs)
	}
}
