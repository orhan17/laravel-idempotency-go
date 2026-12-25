package idempotency

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"fmt"
	"hash"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"go.laravel.com/web"
)

// fingerprintOf returns a hash of what makes the request the same as another:
// its method, host, path, query, content type and body. The order of JSON keys
// and of form and query fields doesn't count, and neither does a form's CSRF
// token, which belongs to the session.
func fingerprintOf(r *web.Request) (string, error) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))

	p := printer{sha256.New()}
	p.add("method", r.Method)
	p.add("host", strings.ToLower(r.Hostname()))
	p.add("path", r.URL.EscapedPath())
	p.add("query", sortedForm(r.URL.RawQuery, ""))
	p.add("type", mediaType)

	if mediaType == "multipart/form-data" {
		// The boundary between the parts is new in every request, so the
		// parsed fields and files are compared. They also remain when an
		// earlier middleware has already read the body.
		form, err := r.Bind[map[string]any]()
		if err != nil {
			return "", err
		}
		delete(form, csrfField)
		if err := p.input("form", form); err != nil {
			return "", err
		}

		return p.sum(), nil
	}

	raw, err := bodyOf(r)
	if err != nil {
		return "", err
	}
	switch {
	case r.IsJSON():
		p.add("body", string(sortedJSON(raw)))
	case mediaType == "application/x-www-form-urlencoded":
		p.add("body", sortedForm(string(raw), csrfField))
	default:
		p.add("body", string(raw))
	}

	return p.sum(), nil
}

// bodyOf returns the request's body and leaves it readable again.
func bodyOf(r *web.Request) ([]byte, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		if web.StatusOf(err) < http.StatusInternalServerError {
			return nil, err
		}

		return nil, &web.Error{Status: http.StatusBadRequest, Message: "The request body could not be read.", Err: err}
	}
	if len(raw) == 0 && r.ContentLength != 0 {
		return nil, misconfigured("an earlier middleware read the request's body, so a repeat can't be told from a different request: put the body back into r.Body after reading it")
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))

	return raw, nil
}

// sortedJSON returns raw without its whitespace and with its keys in order.
// Numbers keep their digits, because two IDs past 2^53 may be one float64.
func sortedJSON(raw []byte) []byte {
	if nestsDeeply(raw) {
		return raw
	}
	value := jsontext.Value(bytes.Clone(raw))
	if err := value.Format(jsontext.ReorderRawObjects(true)); err != nil {
		return raw
	}

	return value
}

// maxNesting is how deep Laravel lets JSON input nest. It refuses deeper input
// only after the middleware, and sorting that would take long.
const maxNesting = 64

func nestsDeeply(raw []byte) bool {
	dec := jsontext.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(true))
	for {
		if _, err := dec.ReadToken(); err != nil {
			return false
		}
		if dec.StackDepth() > maxNesting {
			return true
		}
	}
}

const csrfField = "_token"

// sortedForm returns an encoded form or query with its fields in order, except
// the skipped one.
func sortedForm(raw, skip string) string {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return raw
	}
	values.Del(skip)

	return values.Encode()
}

// printer hashes named values, each with its length, so that no two lists of
// values read the same.
type printer struct{ hash.Hash }

func (p printer) add(name, value string) {
	fmt.Fprintf(p, "%d:%s=%d:%s;", len(name), name, len(value), value)
}

func (p printer) sum() string { return hex.EncodeToString(p.Sum(nil)) }

// input adds a parsed form's fields and files.
func (p printer) input(path string, value any) error {
	switch value := value.(type) {
	case map[string]any:
		p.add(path, fmt.Sprintf("map %d", len(value)))
		for _, key := range slices.Sorted(maps.Keys(value)) {
			p.add("key", key)
			if err := p.input("value", value[key]); err != nil {
				return err
			}
		}
	case []any:
		p.add(path, fmt.Sprintf("list %d", len(value)))
		for _, item := range value {
			if err := p.input("item", item); err != nil {
				return err
			}
		}
	case *web.Upload:
		file, err := value.Open()
		if err != nil {
			return fmt.Errorf("idempotency: reading an upload: %w", err)
		}
		defer file.Close()
		contents := sha256.New()
		if _, err := io.Copy(contents, file); err != nil {
			return fmt.Errorf("idempotency: reading an upload: %w", err)
		}
		p.add(path, "file")
		p.add("name", value.Name)
		p.add("contents", hex.EncodeToString(contents.Sum(nil)))
	default:
		p.add(path, fmt.Sprintf("%T %v", value, value))
	}

	return nil
}
