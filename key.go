package idempotency

import (
	"crypto/rand"
	"errors"
	"fmt"
	"html/template"
	"mime"
	"net/http"
	"strings"

	"go.laravel.com/web"
)

const maxKeyLength = 255

// keyOf returns the request's key, or "" for a request to let through. The
// header wins over the form field.
func keyOf(r *web.Request, cfg Config) (string, error) {
	keys := r.Header.Values(cfg.Header)
	if len(keys) > 1 {
		return "", invalidKey("The idempotency key can be sent only once.")
	}

	key, where := "", "The "+cfg.Header+" header"
	if len(keys) == 1 {
		key = keys[0]
	}
	if key == "" && cfg.Input != "" && isForm(r) {
		where += " or the " + cfg.Input + " field"
		form, err := r.Bind[map[string]any]()
		if err != nil {
			return "", err
		}
		switch value := form[cfg.Input].(type) {
		case nil:
		case string:
			key = value
		default:
			return "", invalidKey("The idempotency key must be a single value.")
		}
	}

	if key == "" {
		if cfg.IgnoreEmptyKey {
			return "", nil
		}

		return "", &web.Error{Status: http.StatusBadRequest, Message: where + " is required.", Err: ErrMissingKey}
	}
	if problem := problemOf(key); problem != "" {
		return "", invalidKey("The idempotency key " + problem + ".")
	}

	return key, nil
}

func invalidKey(message string) error {
	return &web.Error{Status: http.StatusBadRequest, Message: message, Err: ErrInvalidKey}
}

// problemOf returns what is wrong with a key, or "".
func problemOf(key string) string {
	switch {
	case strings.TrimSpace(key) == "":
		return "can't be blank"
	case len(key) > maxKeyLength:
		return fmt.Sprintf("can't be longer than %d bytes", maxKeyLength)
	case strings.ContainsFunc(key, func(c rune) bool { return c < 0x20 || c == 0x7f }):
		return "can't contain control characters"
	}

	return ""
}

// isForm reports whether an HTML form sent the request's body.
func isForm(r *web.Request) bool {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))

	return mediaType == "application/x-www-form-urlencoded" || mediaType == "multipart/form-data"
}

// field is the view function idempotencyField. It renders a hidden input with
// the given key, or with a new one.
func (p *Idempotency) field(key ...string) (template.HTML, error) {
	if p.cfg.Input == "" {
		return "", errors.New("idempotency: idempotencyField needs a field name: set Config.Input (IDEMPOTENCY_INPUT)")
	}
	value := ""
	switch len(key) {
	case 0:
		value = rand.Text()
	case 1:
		value = key[0]
		if problem := problemOf(value); problem != "" {
			return "", fmt.Errorf("idempotency: the key given to idempotencyField %s", problem)
		}
	default:
		return "", errors.New("idempotency: idempotencyField takes one key at most")
	}

	return template.HTML(`<input type="hidden" name="` + template.HTMLEscapeString(p.cfg.Input) +
		`" value="` + template.HTMLEscapeString(value) + `" autocomplete="off">`), nil
}
