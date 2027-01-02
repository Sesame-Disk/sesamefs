package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v2 "github.com/Sesame-Disk/sesamefs/internal/api/v2"
	authpkg "github.com/Sesame-Disk/sesamefs/internal/auth"
	"github.com/Sesame-Disk/sesamefs/internal/middleware"
	"golang.org/x/time/rate"
)

// Starting a login is anonymous and writes to the database, so every route that
// starts one is limited per client address, and all of them share the limit.
// OIDC is off here: a request that passes the limiter answers 503.
func TestLoginStartIsLimitedPerClientAddress(t *testing.T) {
	s := createTestServer()
	s.authHandler = v2.NewAuthHandler(nil, s.config)
	s.permMiddleware = middleware.NewPermissionMiddleware(nil)
	s.authRateLimiter = middleware.NewRateLimiter(rate.Every(time.Minute), 1)
	t.Cleanup(s.authRateLimiter.Stop)
	s.loginStartRateLimiter = middleware.NewRateLimiter(rate.Every(time.Minute), 3)
	t.Cleanup(s.loginStartRateLimiter.Stop)
	s.registerCoreRoutes()
	s.registerAPIV2Routes("")
	s.registerAPIV21Routes("")

	start := func(path, address string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = address + ":40000"
		rec := httptest.NewRecorder()
		s.router.ServeHTTP(rec, req)
		return rec
	}

	const limited, other = "198.51.100.1", "198.51.100.2"
	for i := range 3 {
		if rec := start("/client-sso/link-token/", limited); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("login start %d = %d %s", i+1, rec.Code, rec.Body.String())
		}
	}

	for _, path := range []string{
		"/oauth/login", "/oauth/login/",
		"/client-sso", "/client-sso/", "/client-sso/link-token", "/client-sso/link-token/",
		"/api/v2/auth/oidc/login", "/api/v2/auth/oidc/login/",
		"/api/v2.1/auth/oidc/login", "/api/v2.1/auth/oidc/login/",
	} {
		rec := start(path, limited)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s over the limit = %d, Retry-After %q", path, rec.Code, rec.Header().Get("Retry-After"))
		}
	}
	if code := start("/client-sso/link-token/", other).Code; code != http.StatusServiceUnavailable {
		t.Errorf("another address = %d, want 503", code)
	}
}

// countingPendingLogins counts the reads that a poll makes.
type countingPendingLogins struct {
	authpkg.PendingLogins
	reads int
}

func (p *countingPendingLogins) Result(secret string) ([]byte, error) {
	p.reads++
	return p.PendingLogins.Result(secret)
}

// The poll is anonymous and reads the database. A request that cannot be a real
// poll, or is over the limit, gets the usual answer without a read.
func TestDesktopLoginPollDoesNotReadTheDatabaseWithoutLimit(t *testing.T) {
	s := createTestServer()
	s.ssoStore = newClientSSOStore(nil, s.config)
	pending := &countingPendingLogins{PendingLogins: s.ssoStore.pending}
	s.ssoStore.pending = pending
	s.ssoPollRateLimiter = middleware.NewRateLimiter(rate.Every(time.Minute), 2)
	t.Cleanup(s.ssoPollRateLimiter.Stop)
	s.registerClientSSORoutes(s.router.Group("/api2"))

	poll := func(target, address, want string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api2/client-sso-link"+target, nil)
		req.RemoteAddr = address + ":40000"
		rec := httptest.NewRecorder()
		s.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"`+want+`"`) {
			t.Errorf("poll %s = %d %s, want %s", target, rec.Code, rec.Body.String(), want)
		}
	}

	token, err := s.ssoStore.create()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ssoStore.markSuccess(token, "api-token", "user@example.com"); err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{"", "/", "/short", "/short/", "/" + token + "0/", "/" + strings.ToUpper(strings.Repeat("a", 40)) + "/", "?token=short/"} {
		poll(target, "198.51.100.1", "waiting")
	}
	if pending.reads != 0 {
		t.Errorf("malformed tokens were read %d times", pending.reads)
	}

	poll("/"+token+"/", "198.51.100.1", "success")
	poll("?token="+token+"/", "198.51.100.1", "success")
	poll("/"+token+"/", "198.51.100.1", "waiting")
	if pending.reads != 2 {
		t.Errorf("%d reads, want 2: the third poll is over the limit", pending.reads)
	}
	poll("/"+token+"/", "198.51.100.2", "success")
}
