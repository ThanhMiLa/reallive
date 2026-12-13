package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestResolvePort(t *testing.T) {
	t.Run("defaults to 8084 when unset", func(t *testing.T) {
		port, err := resolvePort(func(string) (string, bool) {
			return "", false
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if port != defaultPort {
			t.Fatalf("expected %d, got %d", defaultPort, port)
		}
	})

	t.Run("accepts valid port override", func(t *testing.T) {
		port, err := resolvePort(func(string) (string, bool) {
			return " 9084 ", true
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if port != 9084 {
			t.Fatalf("expected 9084, got %d", port)
		}
	})

	t.Run("rejects invalid port", func(t *testing.T) {
		for _, value := range []string{"0", "70000", "abc"} {
			if _, err := resolvePort(func(string) (string, bool) {
				return value, true
			}); err == nil {
				t.Fatalf("expected error for PORT=%q", value)
			}
		}
	})
}

func TestHealthLiveEndpoint(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/internal/health/live", nil)
	rec := httptest.NewRecorder()

	newHandler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("expected Content-Type application/json, got %q", got)
	}
	if got := rec.Body.String(); got != `{"status":"ok"}` {
		t.Fatalf("expected body {\"status\":\"ok\"}, got %q", got)
	}
}
