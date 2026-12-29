package engine

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"helm.sh/helm/v3/pkg/getter"

	"github.com/gpillon/k4all-operator/internal/egress"
)

// retries says how a download that failed is asked for again within one try
// of its component. A server that answers some requests with 503 must not end
// that try: the next one is a minute away, and has all the downloads of the
// component before it again (k4all-operator#263). The zero value asks once.
type retries struct {
	// waits are the waits before the second request and each one after it.
	waits []time.Duration
	// maxRetryAfter bounds the wait that a server asks for.
	maxRetryAfter time.Duration
	// window is how long after the first request the last one can start: a
	// place that hangs holds the reconcile for one timeout, not for four.
	window time.Duration
}

var downloadRetries = retries{
	waits:         []time.Duration{time.Second, 2 * time.Second, 4 * time.Second},
	maxRetryAfter: 5 * time.Second,
	window:        20 * time.Second,
}

// do calls download until it works, fails for good (temporary), or was called
// often enough. It returns the error of the last call as it is: the status
// shows it, and a count or a time in it would make each failure a new status.
func (r retries) do(ctx context.Context, download func() error) error {
	first := time.Now()
	for i := 0; ; i++ {
		err := download()
		if err == nil || i >= len(r.waits) || ctx.Err() != nil || !temporary(err) {
			return err
		}
		wait := r.waits[i]
		wait += rand.N(wait/4 + 1) // the clusters of one release do not ask in step
		var answer *answerError
		if errors.As(err, &answer) && answer.retryAfter > 0 {
			wait = min(answer.retryAfter, r.maxRetryAfter)
		}
		if time.Since(first)+wait > r.window {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

// answerError is an answer that is not the file, from a server that may have
// it: errSourceGone is for one that has not.
type answerError struct {
	code       int
	url        string
	retryAfter time.Duration // 0: the server did not say, or not in seconds
}

func (e *answerError) Error() string { return fmt.Sprintf("HTTP %d from %s", e.code, e.url) }

func newAnswerError(resp *http.Response, source string) *answerError {
	seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
	return &answerError{code: resp.StatusCode, url: source, retryAfter: time.Duration(seconds) * time.Second}
}

// helmAnswer is the text of Helm's HTTP getter for an answer that is not 200:
// it has no type for it.
var helmAnswer = regexp.MustCompile(`^failed to fetch .* : (\d{3})\b`)

// http2Failure is a connection or a stream that broke while a body was read
// over HTTP/2: net/http does not export those types.
var http2Failure = regexp.MustCompile(`\b(stream error: |connection error: |http2: )`)

// temporary tells whether the same download can work a moment later: the
// server is busy or broken (429, 5xx), or the network failed. A file, chart or
// version that does not exist, a refusal, a bad certificate, a bad URL and a
// proxy that cannot be told stay what they are.
func temporary(err error) bool {
	if errors.Is(err, egress.ErrSettings) {
		return false
	}
	var answer *answerError
	if errors.As(err, &answer) {
		return temporaryCode(answer.code)
	}
	if found := helmAnswer.FindStringSubmatch(err.Error()); found != nil {
		code, _ := strconv.Atoi(found[1])
		return temporaryCode(code)
	}
	var certificate *tls.CertificateVerificationError
	if errors.As(err, &certificate) {
		return false
	}
	var request *url.Error // what http.Client returns when no answer came
	if errors.As(err, &request) {
		return request.Op != "parse"
	}
	// The body broke off.
	var network *net.OpError
	var late interface {
		error
		Timeout() bool
	}
	return errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &network) ||
		errors.As(err, &late) && late.Timeout() || http2Failure.MatchString(err.Error())
}

func temporaryCode(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// getters are Helm's getters, each request of which is retried: the index of
// a chart repository and a chart are one request each. The error of one says
// which way it went when a proxy is set.
func (r retries) getters(ctx context.Context, helm getter.Providers, source *egress.Source) getter.Providers {
	out := make(getter.Providers, 0, len(helm))
	for _, provider := range helm {
		out = append(out, getter.Provider{Schemes: provider.Schemes, New: func(options ...getter.Option) (getter.Getter, error) {
			g, err := provider.New(options...)
			return getterFunc(func(from string, options ...getter.Option) (body *bytes.Buffer, err error) {
				err = r.do(ctx, func() error {
					body, err = g.Get(from, options...)
					return err
				})
				return body, source.Explain(ctx, from, err)
			}), err
		}})
	}
	return out
}

type getterFunc func(source string, options ...getter.Option) (*bytes.Buffer, error)

func (f getterFunc) Get(source string, options ...getter.Option) (*bytes.Buffer, error) {
	return f(source, options...)
}
