// Package httpx renders RFC 9457 problem+json errors with a machine-readable
// code, and server-sent-event streams.
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"syscall"
)

// ContentTypeProblem is the media type of every error body.
const ContentTypeProblem = "application/problem+json"

var log = slog.Default().With("component", "httpx")

// Problem is an RFC 9457 problem-details error. It implements error so a
// handler can return it directly; ResponseError renders it.
//
// Code is the machine-readable discriminator clients branch on.
type Problem struct {
	Status int
	Code   string
	Title  string
	Detail string
}

// Error implements error.
func (p *Problem) Error() string {
	if p.Detail != "" {
		return fmt.Sprintf("%d %s: %s", p.Status, p.Title, p.Detail)
	}
	return fmt.Sprintf("%d %s", p.Status, p.Title)
}

func newProblem(status int, code, format string, args ...any) *Problem {
	p := &Problem{Status: status, Code: code, Title: http.StatusText(status)}
	if format != "" {
		p.Detail = fmt.Sprintf(format, args...)
	}
	return p
}

// BadRequest is a 400.
func BadRequest(code, f string, a ...any) *Problem {
	return newProblem(http.StatusBadRequest, code, f, a...)
}

// Unauthorized is a 401: the caller's identity could not be established.
func Unauthorized(code, f string, a ...any) *Problem {
	return newProblem(http.StatusUnauthorized, code, f, a...)
}

// Forbidden is a 403: the caller is known but not allowed.
func Forbidden(code, f string, a ...any) *Problem {
	return newProblem(http.StatusForbidden, code, f, a...)
}

// NotFound is a 404.
func NotFound(code, f string, a ...any) *Problem {
	return newProblem(http.StatusNotFound, code, f, a...)
}

// Conflict is a 409.
func Conflict(code, f string, a ...any) *Problem {
	return newProblem(http.StatusConflict, code, f, a...)
}

func write(w http.ResponseWriter, p *Problem, instance string) {
	body := struct {
		Type     string `json:"type"`
		Title    string `json:"title"`
		Status   int    `json:"status"`
		Detail   string `json:"detail,omitempty"`
		Instance string `json:"instance,omitempty"`
		Code     string `json:"code,omitempty"`
	}{
		Type:     "about:blank",
		Title:    p.Title,
		Status:   p.Status,
		Detail:   p.Detail,
		Instance: instance,
		Code:     p.Code,
	}
	data, _ := json.Marshal(body)
	w.Header().Set("Content-Type", ContentTypeProblem)
	w.WriteHeader(p.Status)
	_, _ = w.Write(append(data, '\n'))
}

// ResponseError renders a *Problem anywhere in the error chain as is; any
// other error is logged and answered with a generic 500 so internals never
// reach the client.
func ResponseError(w http.ResponseWriter, r *http.Request, err error) {
	var p *Problem
	if errors.As(err, &p) {
		write(w, p, r.URL.Path)
		return
	}
	if clientGone(r, err) {
		// Nobody is left to read an answer; this is not a server error.
		log.Debug("client went away", "method", r.Method, "path", r.URL.Path, "error", err)
		return
	}
	log.Error("unhandled handler error", "method", r.Method, "path", r.URL.Path, "error", err)
	write(w, &Problem{Status: http.StatusInternalServerError, Code: "internal", Title: http.StatusText(http.StatusInternalServerError)}, r.URL.Path)
}

// clientGone reports whether err comes from the client disconnecting: the
// request context was canceled, or writing the response hit a closed socket.
func clientGone(r *http.Request, err error) bool {
	return errors.Is(r.Context().Err(), context.Canceled) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)
}

// NotFoundHandler answers unknown /api/ routes with a problem.
var NotFoundHandler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	write(w, NotFound("not_found", "no such route: %s %s", r.Method, r.URL.Path), r.URL.Path)
})
