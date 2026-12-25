package idempotency

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"

	"go.laravel.com/web"
)

// savedVersion changes with savedResponse's meaning.
const savedVersion = 1

// savedResponse is a finished request in the cache.
type savedResponse struct {
	Version     int    `json:"version"`
	Fingerprint string `json:"fingerprint"`
	Status      int    `json:"status"`
	// Header has its values as bytes, because they may not be UTF-8.
	Header map[string][][]byte `json:"header"`
	Body   []byte              `json:"body"`
	// Replayable is false for a finished request whose response isn't here.
	Replayable bool `json:"replayable"`
}

// skippedHeaders belong to one connection, client or moment, so they are
// neither stored nor replayed.
var skippedHeaders = []string{
	"Connection", "Content-Length", "Date", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Set-Cookie", "Te", "Trailer", "Transfer-Encoding", "Upgrade", web.RequestIDHeader,
}

func save(res *web.Response, fingerprint string, replayable bool) savedResponse {
	saved := savedResponse{Version: savedVersion, Fingerprint: fingerprint, Status: statusOf(res), Replayable: replayable}
	if replayable {
		saved.Header, saved.Body = map[string][][]byte{}, res.Body
		for name, values := range res.Header {
			if slices.Contains(skippedHeaders, http.CanonicalHeaderKey(name)) {
				continue
			}
			for _, value := range values {
				saved.Header[name] = append(saved.Header[name], []byte(value))
			}
		}
	}

	return saved
}

// check returns an error for a value this version of the package didn't
// store. Running the handler again would be a guess, so it fails the request.
func (s savedResponse) check() error {
	if s.Version != savedVersion || s.Fingerprint == "" || s.Status < 200 || s.Status > 599 {
		return fmt.Errorf("idempotency: the cache holds a response that this version of the package can't read (version %d, status %d)", s.Version, s.Status)
	}

	return nil
}

func (s savedResponse) response(key string) *web.Response {
	header := http.Header{}
	for name, values := range s.Header {
		for _, value := range values {
			header[name] = append(header[name], string(value))
		}
	}
	header.Set(ReplayedHeader, key)

	return &web.Response{Status: s.Status, Header: header, Body: s.Body}
}

func statusOf(res *web.Response) int { return cmp.Or(res.Status, http.StatusOK) }

// isStream reports whether res is written straight to the connection: a
// stream, a file, or a standard handler. A response doesn't say so itself, but
// a wrapped standard middleware sees only a buffered response's body.
func isStream(r *web.Request, res *web.Response) bool {
	probe := &probeWriter{header: http.Header{}}
	web.WrapMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(_ http.ResponseWriter, hr *http.Request) { next.ServeHTTP(probe, hr) })
	}).Handle(r, func(*web.Request) *web.Response { return res })

	return !probe.wrote
}

type probeWriter struct {
	header http.Header
	wrote  bool
}

func (w *probeWriter) Header() http.Header         { return w.header }
func (w *probeWriter) WriteHeader(int)             { w.wrote = true }
func (w *probeWriter) Write(p []byte) (int, error) { return len(p), nil }
