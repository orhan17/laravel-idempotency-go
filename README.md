# Laravel Idempotency for Laravel Go

[![CI](https://github.com/orhan17/laravel-idempotency-go/actions/workflows/ci.yml/badge.svg)](https://github.com/orhan17/laravel-idempotency-go/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/orhan17/laravel-idempotency-go.svg)](https://pkg.go.dev/github.com/orhan17/laravel-idempotency-go)

A client sends a payment, the connection breaks, and the client sends it again. This middleware charges the card once: the repeat gets the first response from the cache, and your handler doesn't run again.

It is a port of [square1/laravel-idempotency](https://github.com/square1-io/laravel-idempotency) (v14) to [Laravel Go](https://go.laravel.com).

```http
POST /api/payments
Idempotency-Key: 8f7de09d-1738-43f1-a710-13f9957e9d5f
```

| The request | Gets |
| --- | --- |
| New key | The handler's response |
| Same key, same request, finished | The stored response, with `Idempotency-Replayed: <key>` |
| Same key, still running | `409` with `Retry-After: 1`, or [waits](#repeats-of-a-running-request) |
| Same key, different request | `422` |
| No key | `400` |

## Installation

```shell
go get github.com/orhan17/laravel-idempotency-go
```

List the package in `bootstrap/app.go`:

```go
Packages: []laravel.Package{idempotency.New()},
```

Then add the middleware to the routes that change something, **after** their authentication:

```go
import idempotency "github.com/orhan17/laravel-idempotency-go"

route.Middleware(auth.Authenticate{}, idempotency.Middleware{}).
	Post("/payments", payments.Store)
```

The order matters: a stored response skips everything listed after the middleware. If one of Laravel Go's `auth` middleware comes after it, or if it is a global middleware, protected requests fail with a 500 that says what to change.

### Choose a shared cache store

Keys, locks and responses live in the application's cache. Laravel Go's default store is `memory`, which only one server process sees and which is empty after a restart. In production, use `redis` or `database`:

```shell
IDEMPOTENCY_CACHE_STORE=redis
```

The `discard` store can't protect anything, so the application refuses to start with it.

## Settings

| Variable | `Config` field | Default | |
| --- | --- | --- | --- |
| `IDEMPOTENCY_CACHE_DURATION` | `TTL` | `86400` | How long a response is stored, in seconds |
| `IDEMPOTENCY_CACHE_STORE` | `Store` | the default store | The cache store |
| `IDEMPOTENCY_HEADER` | `Header` | `Idempotency-Key` | The header with the key |
| `IDEMPOTENCY_IGNORE_EMPTY_KEY` | `IgnoreEmptyKey` | `false` | Let requests without a key through, unprotected |
| `IDEMPOTENCY_SCOPE` | `Scope` | `user` | Who shares a key: `user`, `ip` or `global` |
| `IDEMPOTENCY_ON_DUPLICATE` | `OnDuplicate` | `replay` | `replay`, or `exception` for a `409` |
| `IDEMPOTENCY_ON_IN_FLIGHT` | `InFlight` | `reject` | `reject`, or `wait` |
| `IDEMPOTENCY_WAIT_TIMEOUT` | `WaitTimeout` | `2` | How long `wait` waits, in seconds |
| `IDEMPOTENCY_LOCK_TTL` | `LockTTL` | `30` | How long a key stays locked after its server crashed, in seconds |
| | `Methods` | POST, PUT, PATCH, DELETE | The protected methods |
| | `Statuses` | all | The kinds of responses to store |
| | `User` | the signed-in user's ID | Whose key it is, under the `user` scope |

Settings without a variable are set in code:

```go
idempotency.New(func(cfg *idempotency.Config) {
	// A server error runs the handler again on the next attempt.
	cfg.Statuses.ServerError = false
	// Everyone on an account shares its keys.
	cfg.User = func(r *web.Request) (string, error) {
		if user := r.User[models.User](); user != nil {
			return user.AccountID, nil
		}

		return "", nil // A guest: the IP address is used.
	}
})
```

A setting that can't work stops the application at startup.

### Repeats of a running request

By default, a repeat of a request that is still running gets a `409`. With `wait`, it waits for the first response, and if that one wasn't stored, it runs the handler itself. A route can choose its own way:

```go
route.Middleware(auth.Authenticate{}, idempotency.Middleware{InFlight: idempotency.Wait}).
	Post("/orders", orders.Store)
```

### Scopes

Under `user`, two users may send the same key without seeing each other's responses. Guests are told apart by IP address. For the event IDs of a trusted webhook sender, share keys between all addresses, and verify the signature before the middleware:

```go
route.Middleware(verifySignature, idempotency.Middleware{Scope: idempotency.ScopeGlobal}).
	Post("/webhooks/billing", webhooks.Billing)
```

## What counts as the same request

The method, host, path, query, content type and body, including the contents of uploads. The order of JSON keys, form fields and query fields doesn't count, and neither does a new multipart boundary. JSON numbers are compared digit by digit, so `9007199254740992` and `9007199254740993` differ, although they are one `float64`.

## What is stored

The status, the body and the headers, except cookies, `Date`, `X-Request-Id` and the headers of the connection. Responses are stored as they are, so think twice before protecting a route that returns a secret, such as a new API token.

- **Errors are stored too**, as in the PHP package: after a `422` for a bad form, the client needs a new key for the corrected form. Turn kinds off with `Statuses`. A `429` is never stored.
- **Streams, files and standard `http.Handler`s** can't be replayed. A repeat gets a `409`, and the handler doesn't run again.
- **Only the response is replayed**, not what the handler did besides it, such as flashing data to the session.

## When things go wrong

- **The client disconnects.** Laravel Go cancels a request's context when its client leaves, which could stop a payment half way. Behind this middleware, the handler goes on for up to `LockTTL`, and its response is stored for the repeat. A route's timeout and the server's shutdown still cancel it.
- **The handler is slow.** The lock is renewed while the handler runs, so a handler slower than `LockTTL` doesn't let a repeat in.
- **The response can't be stored**, for example because it is too large. The client still gets it, the error is reported, and a repeat gets a `409`. If the store is down altogether, the key stays locked for up to `LockTTL`.
- **The cache is down before the handler runs.** The request fails with a 500, and the handler doesn't run.
- **The server crashes** after the handler's work and before the response is stored. No cache can close this gap: once the lock expires, a repeat runs the handler again. If that must never happen, save the key with the row under a unique index:

```go
op, _ := idempotency.Current(r)
payment := models.Payment{Amount: form.Amount, OperationKey: op.Scope + "|" + op.Key}
```

Clients can retry on their own, too: Go's `net/http` client resends a `POST` that has an `Idempotency-Key` header when a reused connection breaks.

## Your own error responses

Match the package's errors in `laravel.Options.Errors`: `ErrMissingKey`, `ErrInvalidKey`, `ErrInProgress`, `ErrDuplicate`, `ErrUnreplayable`, `ErrMismatch` and `ErrMisconfigured`.

```go
Errors: web.Errors{
	Render: func(r *web.Request, err error) *web.Response {
		if errors.Is(err, idempotency.ErrInProgress) {
			return web.JSON(map[string]string{"code": "in_progress"}).WithStatus(http.StatusConflict)
		}

		return nil
	},
},
```

## Differences from the Laravel package

- The handler outlives its client's connection, and the lock is renewed while it runs. In PHP, `lock_ttl` must be longer than the slowest request.
- A `wait`ing repeat runs the handler when the first response wasn't stored. In PHP, it waits until its timeout.
- A `429` is never stored.
- JSON numbers aren't rounded before they are compared.
- A key sent twice in one request is refused.
- Requests for [live validation](https://go.laravel.com/docs/validation) (Precognition) pass without using up the key.
- `InvalidConfigurationException` is mostly a startup error.
- A `User` function that returns `""` falls back to the IP address. In PHP, that is an error.
- There is no `informational` status category, because a Go handler can't answer with a 1xx.
- The request attributes `idempotency-key` and `idempotency-scope` are `idempotency.Current(r)`.
- Stored responses aren't shared with a PHP application.

## Testing

```shell
go test ./...
```

The test with two servers needs a throwaway Redis in `IDEMPOTENCY_TEST_REDIS_URL`, and is skipped without one.

## Contributing

Pull requests are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

The [MIT license](LICENSE.md). The original package is by [Square1](https://github.com/square1-io).
