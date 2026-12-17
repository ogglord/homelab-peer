package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body is not JSON: %v\n%s", err, rec.Body.String())
	}
	return m
}

func TestHelpersStatusAndTitle(t *testing.T) {
	t.Parallel()
	cases := []struct {
		p      *Problem
		status int
	}{
		{BadRequest("c", ""), 400},
		{Unauthorized("c", ""), 401},
		{Forbidden("c", ""), 403},
		{NotFound("c", ""), 404},
		{Conflict("c", ""), 409},
	}
	for _, c := range cases {
		if c.p.Status != c.status || c.p.Title != http.StatusText(c.status) {
			t.Errorf("%+v: want status %d title %q", c.p, c.status, http.StatusText(c.status))
		}
		if c.p.Detail != "" {
			t.Errorf("empty format should give empty detail, got %q", c.p.Detail)
		}
	}
}

func TestResponseErrorMapsProblem(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/peer/claim", nil)
	// Wrapped: handlers may add context with %w.
	err := fmt.Errorf("claim: %w", Conflict("busy", "already running"))
	ResponseError(rec, r, err)

	if rec.Code != 409 {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != ContentTypeProblem {
		t.Fatalf("content-type = %q", ct)
	}
	m := decode(t, rec)
	if m["type"] != "about:blank" || m["title"] != "Conflict" || m["status"] != float64(409) ||
		m["detail"] != "already running" || m["code"] != "busy" || m["instance"] != "/peer/claim" {
		t.Errorf("body = %v", m)
	}
}

func TestResponseErrorHidesGenericErrors(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/peer/hosts", nil)
	ResponseError(rec, r, errors.New("sqlite: permission denied (secret detail)"))

	if rec.Code != 500 {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "secret detail") || strings.Contains(rec.Body.String(), "sqlite") {
		t.Fatalf("internal detail leaked: %s", rec.Body.String())
	}
	m := decode(t, rec)
	if m["code"] != "internal" || m["title"] != "Internal Server Error" {
		t.Errorf("body = %v", m)
	}
	if _, ok := m["detail"]; ok {
		t.Errorf("detail must be absent: %v", m)
	}
}

func TestResponseErrorStaysQuietWhenTheClientLeft(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/peer/stream", nil).WithContext(ctx)
	ResponseError(rec, r, context.Canceled)
	if rec.Body.Len() != 0 {
		t.Fatalf("wrote a problem to a client that is gone: %s", rec.Body.String())
	}
}

func TestNotFoundHandler(t *testing.T) {
	t.Parallel()
	rec := httptest.NewRecorder()
	NotFoundHandler.ServeHTTP(rec, httptest.NewRequest("GET", "/api/nope", nil))
	if rec.Code != 404 {
		t.Fatalf("status = %d", rec.Code)
	}
	if m := decode(t, rec); m["code"] != "not_found" {
		t.Errorf("body = %v", m)
	}
}
