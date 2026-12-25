package idempotency_test

import (
	"errors"
	"net/http"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	idempotency "github.com/orhan17/laravel-idempotency-go"
)

func store(r *web.Request) *web.Response {
	op, _ := idempotency.Current(r)

	return web.Created(map[string]string{"operation": op.Scope + "|" + op.Key})
}

// The README's code.
func Example() {
	verifySignature := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response { return next(r) })
	_ = laravel.Options{
		Packages: []laravel.Package{
			idempotency.New(func(cfg *idempotency.Config) {
				cfg.Statuses.ServerError = false
				cfg.User = func(r *web.Request) (string, error) {
					if user := r.User[User](); user != nil {
						return user.ID, nil
					}

					return "", nil
				}
			}),
		},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Middleware(auth.Authenticate{}, idempotency.Middleware{}).
				Post("/payments", store)
			route.Middleware(auth.Authenticate{}, idempotency.Middleware{InFlight: idempotency.Wait}).
				Post("/orders", store)
			route.Middleware(verifySignature, idempotency.Middleware{Scope: idempotency.ScopeGlobal}).
				Post("/webhooks/billing", store)
		}},
		Errors: web.Errors{
			Render: func(r *web.Request, err error) *web.Response {
				if errors.Is(err, idempotency.ErrInProgress) {
					return web.JSON(map[string]string{"code": "in_progress"}).WithStatus(http.StatusConflict)
				}

				return nil
			},
		},
	}
}
