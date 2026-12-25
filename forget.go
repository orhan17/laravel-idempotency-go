package idempotency

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/console"
)

// forgetCommand deletes a stored response, so that the next request with its
// key runs the handler again.
type forgetCommand struct{ scope string }

func (*forgetCommand) Name() string { return "idempotency:forget" }

func (*forgetCommand) Description() string {
	return "Forget a key's stored response, so its next request runs the handler again"
}

func (*forgetCommand) Arguments() []laravel.Argument {
	return []laravel.Argument{{Name: "KEY", Description: "The idempotency key the client sent", Required: true}}
}

func (f *forgetCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&f.scope, "scope", "", "Who the key belongs to: user:ID, ip:ADDRESS or global")
}

func (f *forgetCommand) Run(ctx context.Context, c *console.Console) error {
	cfg := From(ctx).cfg
	kind, id, _ := strings.Cut(f.scope, ":")
	switch {
	case f.scope == "" && cfg.Scope == ScopeGlobal, f.scope == string(ScopeGlobal):
		f.scope = "global:"
	case f.scope == "global:":
	case id == "" || kind != string(ScopeUser) && kind != string(ScopeIP):
		return console.Usagef("say who the key belongs to with --scope=user:ID, --scope=ip:ADDRESS or --scope=global, not %q", f.scope)
	}

	key := c.Args[0]
	store, name := cfg.storeOf(ctx), responseName(nameOf(f.scope, key))
	found, err := store.Has(ctx, name)
	if err != nil {
		return fmt.Errorf("idempotency: looking for a stored response: %w", err)
	}
	if !found {
		if _, local := store.Store().(*cache.MemoryStore); local {
			return errors.New("the keys live in the server's own memory, which this command can't reach: restart the server to forget them all, or set IDEMPOTENCY_CACHE_STORE to redis or database")
		}

		return fmt.Errorf("no response is stored for the key %q of %s", key, f.scope)
	}
	if err := store.Forget(ctx, name); err != nil {
		return fmt.Errorf("idempotency: forgetting a stored response: %w", err)
	}
	c.Success("Forgot the response. The next request with this key runs its handler again.")

	return nil
}
