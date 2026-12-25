package idempotency_test

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"go.laravel.com/routing"
	"go.laravel.com/web"

	idempotency "github.com/orhan17/laravel-idempotency-go"
)

func absolute(t testing.TB, name string) string {
	t.Helper()
	full, err := filepath.Abs(name)
	if err != nil {
		t.Fatal(err)
	}

	return full
}

const form = "application/x-www-form-urlencoded"

// upload is a multipart body, with a new boundary each time.
func upload(fields [][2]string, files ...[3]string) change {
	return func(r *http.Request) {
		var content bytes.Buffer
		w := multipart.NewWriter(&content)
		for _, field := range fields {
			w.WriteField(field[0], field[1])
		}
		for _, file := range files {
			part, _ := w.CreateFormFile(file[0], file[1])
			io.WriteString(part, file[2])
		}
		w.Close()
		body(w.FormDataContentType(), content.String())(r)
	}
}

func TestWhichRequestsAreTheSame(t *testing.T) {
	one := [][2]string{{"a", "1"}, {"b", "2"}}
	list := [][2]string{{"a[]", "1"}, {"a[]", "2"}}
	for name, c := range map[string]struct {
		first, second change
		same          bool
	}{
		"key order and spaces in JSON":   {asJSON(`{"a":1,"b":{"c":2,"d":3}}`), asJSON(` {"b": {"d":3, "c":2}, "a": 1}`), true},
		"escapes in JSON":                {asJSON(`{"a":"\u0041"}`), asJSON(`{"a":"A"}`), true},
		"a JSON charset":                 {asJSON(`{}`), body("application/json; charset=utf-8", `{}`), true},
		"JSON values":                    {asJSON(`{"a":1}`), asJSON(`{"a":2}`), false},
		"list order in JSON":             {asJSON(`[1,2]`), asJSON(`[2,1]`), false},
		"a JSON number and a string":     {asJSON(`{"a":1}`), asJSON(`{"a":"1"}`), false},
		"integers past 2^53":             {asJSON(`{"id":9007199254740992}`), asJSON(`{"id":9007199254740993}`), false},
		"decimals past a float64":        {asJSON(`{"n":0.10000000000000000001}`), asJSON(`{"n":0.10000000000000000002}`), false},
		"invalid JSON":                   {asJSON(`{"a":`), asJSON(`{"b":`), false},
		"duplicate JSON keys":            {asJSON(`{"a":1,"a":2}`), asJSON(`{"a":1,"a":3}`), false},
		"form field order":               {body(form, "a=1&b=2"), body(form, "b=2&a=1"), true},
		"form values":                    {body(form, "a=1"), body(form, "a=2"), false},
		"form list order":                {body(form, "a[]=1&a[]=2"), body(form, "a[]=2&a[]=1"), false},
		"a broken form":                  {body(form, "a=%zz"), body(form, "a=%zy"), false},
		"content type":                   {body("text/plain", "a"), body("text/css", "a"), false},
		"plain text":                     {body("text/plain", "a"), body("text/plain", "b"), false},
		"query order":                    {path("/orders?a=1&b=2"), path("/orders?b=2&a=1"), true},
		"query values":                   {path("/orders?a=1"), path("/orders?a=2"), false},
		"a broken query":                 {path("/orders?a=%zz"), path("/orders?a=%zy"), false},
		"method":                         {method("PUT"), method("POST"), false},
		"path":                           {path("/orders"), path("/other"), false},
		"an escaped slash in the path":   {path("/items/a%2Fb"), path("/items/a/b"), false},
		"host":                           {func(r *http.Request) { r.Host = "a.test" }, func(r *http.Request) { r.Host = "b.test" }, false},
		"host case":                      {func(r *http.Request) { r.Host = "a.test" }, func(r *http.Request) { r.Host = "A.test" }, true},
		"uploads with a new boundary":    {upload(one, [3]string{"f", "x.txt", "hi"}), upload(one, [3]string{"f", "x.txt", "hi"}), true},
		"multipart field order":          {upload(one), upload([][2]string{{"b", "2"}, {"a", "1"}}), true},
		"multipart fields":               {upload(one), upload([][2]string{{"a", "1"}, {"b", "3"}}), false},
		"multipart field names":          {upload([][2]string{{"a", "1"}}), upload([][2]string{{"b", "1"}}), false},
		"multipart lists":                {upload(list), upload([][2]string{{"a[]", "2"}, {"a[]", "1"}}), false},
		"file contents of the same size": {upload(nil, [3]string{"f", "x.txt", "hi"}), upload(nil, [3]string{"f", "x.txt", "ho"}), false},
		"file names":                     {upload(nil, [3]string{"f", "x.txt", "hi"}), upload(nil, [3]string{"f", "y.txt", "hi"}), false},
		"file fields":                    {upload(nil, [3]string{"f", "x.txt", "hi"}), upload(nil, [3]string{"g", "x.txt", "hi"}), false},
		"the second of two files": {
			upload(nil, [3]string{"f[]", "x", "1"}, [3]string{"f[]", "x", "2"}),
			upload(nil, [3]string{"f[]", "x", "1"}, [3]string{"f[]", "x", "3"}), false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := start(t, setup{routes: func(route *routing.Router) {
				ok := func(*web.Request) *web.Response { return web.Text("other") }
				route.Post("/other", ok)
				route.Post("/items/{id}", ok)
				route.Post("/items/{a}/{b}", ok)
			}})
			first := a.send(key("k"), c.first)
			if first.status == 422 || first.status == 404 {
				t.Fatalf("the first request got %d %s", first.status, first.body)
			}
			second := a.send(key("k"), c.second)
			if c.same {
				second.want(first.status, first.body).replayed("k")
			} else {
				second.want(422, `{"message":"This idempotency key was already used for a different request."}`).replayed("")
			}
			a.assertNothingReported()
		})
	}
}

func TestTheHandlerStillReadsTheBody(t *testing.T) {
	a := start(t, setup{handler: func(r *web.Request, _ int64) *web.Response {
		type input struct {
			Name string      `json:"name"`
			File *web.Upload `json:"file"`
		}
		in, err := r.Bind[input]()
		if err != nil {
			return web.Fail(err)
		}
		if in.File != nil {
			f, err := in.File.Open()
			if err != nil {
				return web.Fail(err)
			}
			defer f.Close()
			content, _ := io.ReadAll(f)

			return web.Text(in.Name + ":" + string(content))
		}
		if in.Name != "" {
			return web.Text(in.Name)
		}
		raw, _ := io.ReadAll(r.Body)

		return web.Text("raw " + string(raw))
	}})
	a.send(key("1"), asJSON(`{"name":"Ada"}`)).want(200, "Ada")
	a.send(key("2"), body(form, "name=Ada")).want(200, "Ada")
	a.send(key("3"), body("text/csv", "a,b")).want(200, "raw a,b")
	a.send(key("4"), upload([][2]string{{"name", "Ada"}}, [3]string{"file", "x", "hi"})).want(200, "Ada:hi")
}

func TestAStandardHandlerGetsItsBody(t *testing.T) {
	a := start(t, setup{routes: func(route *routing.Router) {
		route.Handle("POST /std", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			io.WriteString(w, r.FormValue("a"))
		}))
	}})
	a.send(path("/std"), key("k"), upload([][2]string{{"a", "1"}})).want(200, "1")
	a.send(path("/std"), key("k"), upload([][2]string{{"a", "2"}})).wantStatus(422)
}

func TestABodyOverItsLimitIsRefusedBeforeTheHandler(t *testing.T) {
	a := start(t, setup{routes: func(route *routing.Router) {
		route.Post("/small", func(*web.Request) *web.Response { panic("ran") }).Limits(web.Limits{Body: 10})
	}})
	a.send(path("/small"), key("k"), asJSON(`"`+strings.Repeat("a", 20)+`"`)).wantStatus(413)
	a.send(path("/small"), key("k"), body("text/plain", strings.Repeat("a", 20))).wantStatus(413)
	a.assertNothingReported()
}

func TestAnInputParsedEarlierIsStillCompared(t *testing.T) {
	parse := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		if err := r.ParseInput(); err != nil {
			return web.Fail(err)
		}

		return next(r)
	})
	a := start(t, setup{middleware: []web.Middleware{parse, idempotency.Middleware{}}})
	for name, bodies := range map[string][2]change{
		"json":   {asJSON(`{"a":1}`), asJSON(`{"a":2}`)},
		"form":   {body(form, "a=1"), body(form, "a=2")},
		"upload": {upload([][2]string{{"a", "1"}}), upload([][2]string{{"a", "2"}})},
	} {
		a.send(key(name), bodies[0]).wantStatus(201)
		a.send(key(name), bodies[1]).wantStatus(422)
		a.send(key(name), bodies[0]).wantStatus(201).replayed(name)
	}
}

func TestABodySomethingElseReadIsRefused(t *testing.T) {
	drain := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		io.Copy(io.Discard, r.Body)

		return next(r)
	})
	a := start(t, setup{middleware: []web.Middleware{drain, idempotency.Middleware{}}})
	a.send(key("k"), body("text/plain", "a")).wantStatus(500)
	a.assertRuns(0)
	a.assertReported(idempotency.ErrMisconfigured)
	a.send(key("k")).wantStatus(201)
}
