// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientConnection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private-test-key" {
			t.Error("request used unexpected credentials")
		}
		if r.Header.Get("User-Agent") != "terraform-provider-obot/test Terraform/1.14.0" {
			t.Error("request did not identify the provider")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/prefix/api/api-keys/auth":
			if r.Method != http.MethodPost {
				t.Error("scope validation must use POST")
			}
			_, _ = w.Write([]byte(`{"allowed":true,"scopes":{"canAccessAPI":true}}`))
		case "/prefix/api/me":
			_, _ = w.Write([]byte(`{"id":"42","email":"test@example.com","username":"test"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	for _, suffix := range []string{"/prefix", "/prefix/", "/prefix/api", "/prefix/api/"} {
		t.Run(suffix, func(t *testing.T) {
			conn, err := New(server.URL+suffix, "private-test-key", "terraform-provider-obot/test Terraform/1.14.0")
			if err != nil {
				t.Fatal(err)
			}
			if err := conn.Validate(t.Context()); err != nil {
				t.Fatal(err)
			}
			user, err := conn.CurrentUser(t.Context())
			if err != nil || user.ID != "42" {
				t.Fatalf("current user: %v, error: %v", user, err)
			}
			for _, output := range []string{fmt.Sprintf("%v", conn), fmt.Sprintf("%+v", conn), fmt.Sprintf("%#v", conn), fmt.Sprintf("%+v", *conn)} {
				if strings.Contains(output, "private-test-key") {
					t.Fatal("client formatting exposed credentials")
				}
			}
		})
	}
}

func TestClientAuthenticationErrors(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{name: "rejected", status: 200, body: `{"allowed":false}`, want: "rejected"},
		{name: "missing scope", status: 200, body: `{"allowed":true,"scopes":{"canAccessAPI":false}}`, want: "missing API access"},
		{name: "forbidden", status: 403, body: "private-test-key", want: "HTTP 403"},
		{name: "login redirect", status: 302, body: "private-test-key", want: "HTTP 302"},
		{name: "invalid JSON", status: 200, body: "private-test-key", want: "decoding"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "/login")
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			conn, err := New(server.URL, "private-test-key", "test")
			if err != nil {
				t.Fatal(err)
			}
			err = conn.Validate(t.Context())
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
			if strings.Contains(err.Error(), "private-test-key") {
				t.Fatal("error exposed credentials")
			}
		})
	}
}

func TestClientRejectsUnsafeURLs(t *testing.T) {
	for _, value := range []string{"", "localhost:8080", "ftp://localhost", "https://user:password@localhost", "https://localhost?token=secret", "https://localhost/#secret"} {
		_, err := New(value, "test-key", "test")
		if err == nil {
			t.Errorf("accepted invalid URL %q", value)
		}
	}
}

func TestClientCancellation(t *testing.T) {
	conn, err := New("http://127.0.0.1:1", "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = conn.CurrentUser(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

const modifiedMessage = "Operation cannot be fulfilled on gitcredentials.obot.obot.ai \"gc15v77g\": the object has been modified; please apply your changes to the latest version and try again"

// conflictClient answers the first conflicts DELETEs with 409 (every one when
// conflicts is negative), then 204, and 404 to reads once deleted.
func conflictClient(t *testing.T, conflicts int32, deletes *atomic.Int32) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.NotFound(w, r)
			return
		}
		if n := deletes.Add(1); conflicts < 0 || n <= conflicts {
			http.Error(w, modifiedMessage, http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	c, err := New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	c.conflictBackoff = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	c.conflictBudget = time.Minute
	return c
}

func TestDeleteGitCredentialRetriesModifiedConflict(t *testing.T) {
	var deletes atomic.Int32
	c := conflictClient(t, 1, &deletes)
	if err := c.DeleteGitCredential(t.Context(), "gc15v77g"); err != nil {
		t.Fatal(err)
	}
	if deletes.Load() != 2 {
		t.Fatalf("DELETE sent %d times, want 2", deletes.Load())
	}
}

func TestDeleteGitCredentialGivesUpOnPersistentConflict(t *testing.T) {
	var deletes atomic.Int32
	c := conflictClient(t, -1, &deletes)
	err := c.DeleteGitCredential(t.Context(), "gc15v77g")
	if err == nil || !strings.Contains(err.Error(), "HTTP 409") || !strings.Contains(err.Error(), "been modified") {
		t.Fatalf("error = %v, want the API's 409 message", err)
	}
	if deletes.Load() != 4 {
		t.Fatalf("DELETE sent %d times, want 4", deletes.Load())
	}
}

func TestOtherConflictsAreNotRetried(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "credential is used by a catalog", http.StatusConflict)
	}))
	defer server.Close()
	c, err := New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	c.conflictBackoff = []time.Duration{time.Millisecond}
	if err := c.DeleteGitCredential(t.Context(), "gc15v77g"); err == nil || calls.Load() != 1 {
		t.Fatalf("err = %v, calls = %d, want one failed call", err, calls.Load())
	}
}

func TestRetryOnlyAppliesToDelete(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, modifiedMessage, http.StatusConflict)
	}))
	defer server.Close()
	c, err := New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	c.conflictBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	if _, err := c.UpdateGitCredential(t.Context(), "gc15v77g", GitCredentialManifest{DisplayName: "x"}); err == nil || calls.Load() != 1 {
		t.Fatalf("err = %v, calls = %d, want one failed PATCH", err, calls.Load())
	}
}

func TestDeleteConflictRetryStopsWhenContextEnds(t *testing.T) {
	var deletes atomic.Int32
	c := conflictClient(t, -1, &deletes)
	c.conflictBackoff = []time.Duration{time.Hour}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := c.DeleteGitCredential(ctx, "gc15v77g")
	var failure *HTTPError
	if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &failure) || failure.StatusCode != http.StatusConflict {
		t.Fatalf("error = %v, want the deadline and the 409", err)
	}
}

func TestDeleteConflictBackoffIsBounded(t *testing.T) {
	var total time.Duration
	for _, wait := range deleteConflictBackoff {
		total += wait
	}
	if total < 2*time.Second || total > 10*time.Second {
		t.Fatalf("total backoff %v, want a few seconds", total)
	}
}

func TestDeleteConflictRetryAttemptsShareOneDeadline(t *testing.T) {
	var deletes atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deletes.Add(1) == 1 {
			http.Error(w, modifiedMessage, http.StatusConflict)
			return
		}
		select { // stall the retry until the client gives up
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	c, err := New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	c.conflictBackoff = []time.Duration{time.Millisecond, time.Millisecond}
	c.conflictBudget = 100 * time.Millisecond
	start := time.Now()
	err = c.DeleteGitCredential(t.Context(), "gc15v77g")
	var failure *HTTPError
	if !errors.As(err, &failure) || failure.StatusCode != http.StatusConflict || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want the 409 and the deadline", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("took %v, the stalled retry was not cut off by the budget", elapsed)
	}
}

func TestDeleteConflictThenNotFoundIsSuccess(t *testing.T) {
	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deletes.Add(1) == 1 {
			http.Error(w, modifiedMessage, http.StatusConflict)
			return
		}
		http.NotFound(w, r) // an earlier attempt's delete had landed
	}))
	defer server.Close()
	c, err := New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	c.conflictBackoff = []time.Duration{time.Millisecond}
	c.conflictBudget = 50 * time.Millisecond
	if err := c.DeleteGitCredential(t.Context(), "gc15v77g"); err != nil {
		t.Fatalf("a 404 for a delete that landed must count as success, got %v", err)
	}
}

func TestDeleteConflictRetryCutMidMessageKeepsLastWholeConflict(t *testing.T) {
	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deletes.Add(1) == 1 {
			http.Error(w, modifiedMessage, http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusConflict) // headers, then the message never comes
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	c, err := New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	c.conflictBackoff = []time.Duration{time.Millisecond}
	c.conflictBudget = 100 * time.Millisecond
	err = c.DeleteGitCredential(t.Context(), "gc15v77g")
	if !errors.Is(err, context.DeadlineExceeded) || err == nil || !strings.Contains(err.Error(), "been modified") {
		t.Fatalf("error = %v, want the deadline and the first conflict's message", err)
	}
}

func TestDeleteConflictThenNotFoundCutMidMessageIsSuccess(t *testing.T) {
	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deletes.Add(1) == 1 {
			http.Error(w, modifiedMessage, http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNotFound) // the delete had landed; the message never finishes
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	c, err := New(server.URL, "test-key", "test")
	if err != nil {
		t.Fatal(err)
	}
	c.conflictBackoff = []time.Duration{time.Millisecond}
	c.conflictBudget = 100 * time.Millisecond
	if err := c.DeleteGitCredential(t.Context(), "gc15v77g"); err != nil {
		t.Fatalf("a 404 cut mid-message must still count as success, got %v", err)
	}
}
