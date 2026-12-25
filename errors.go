package idempotency

import (
	"errors"
	"fmt"
	"net/http"

	"go.laravel.com/web"
)

// The errors the middleware answers with. Match them with errors.Is in
// laravel.Options.Errors to render them your own way.
var (
	// ErrMissingKey is a protected request without a key, a 400.
	ErrMissingKey = errors.New("idempotency: the request has no idempotency key")
	// ErrInvalidKey is a key that is blank, longer than 255 bytes, sent
	// twice, or has control characters, a 400.
	ErrInvalidKey = errors.New("idempotency: the idempotency key is invalid")
	// ErrInProgress is a repeat of a request that is still running, a 409
	// with a Retry-After header.
	ErrInProgress = errors.New("idempotency: a request with this key is still running")
	// ErrDuplicate is a repeat of a finished request under [Refuse], a 409.
	ErrDuplicate = errors.New("idempotency: the request is a duplicate")
	// ErrUnreplayable is a repeat of a finished request whose response was a
	// stream or a file, or couldn't be stored, a 409.
	ErrUnreplayable = errors.New("idempotency: the response can't be replayed")
	// ErrMismatch is a key used again for a different request, a 422.
	ErrMismatch = errors.New("idempotency: the key was used for a different request")
	// ErrMisconfigured is a middleware that can't protect its route, a
	// reported 500.
	ErrMisconfigured = errors.New("idempotency: the middleware can't protect this route")
	// ErrLockLost is reported when a running request couldn't keep its lock,
	// so a repeat may have run the handler too.
	ErrLockLost = errors.New("idempotency: a running request lost its lock")
	// ErrNotStored is reported when a finished request's response couldn't
	// be stored in full.
	ErrNotStored = errors.New("idempotency: the response couldn't be stored")
	// ErrLocalStore is reported once in production when the keys live in the
	// memory of one server, because nothing chose another store.
	ErrLocalStore = errors.New("idempotency: the keys live in this server's memory, so a repeat that reaches another server, or comes after a restart, runs its handler again: set IDEMPOTENCY_CACHE_STORE to redis or database, or to memory if this is the only server")
)

func refuse(status int, kind error, message string) *web.Response {
	return web.Fail(&web.Error{Status: status, Message: message, Err: kind})
}

func inProgress(message string) *web.Response {
	return web.Fail(&web.Error{
		Status:  http.StatusConflict,
		Message: message,
		Header:  http.Header{"Retry-After": {"1"}},
		Err:     ErrInProgress,
	})
}

func misconfigured(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrMisconfigured}, args...)...)
}
