//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	apipkg "github.com/Sesame-Disk/sesamefs/internal/api"
	authpkg "github.com/Sesame-Disk/sesamefs/internal/auth"
	"github.com/Sesame-Disk/sesamefs/internal/config"
	"github.com/google/uuid"
)

// loginRegions are backend processes that share only Cassandra, as regions behind
// one geographic hostname do.
type loginRegions struct {
	cfg      *config.Config
	provider *oidcProjectionMockProvider
	a, b, c  http.Handler
	email    string
}

func newLoginRegions(t *testing.T) *loginRegions {
	t.Helper()
	orgID, stamp := uuid.NewString(), time.Now().UnixNano()
	email := fmt.Sprintf("inttest-login-regions-%d@sesamefs.local", stamp)
	provider := newOIDCProjectionMockProvider(t, oidcProjectionIdentity{
		Subject: fmt.Sprintf("login-regions-%d", stamp), Email: email, Name: "Login Regions", OrgID: orgID, Roles: []string{"admin"},
	})
	cfg := oidcProjectionTestConfig(provider.server.URL, fmt.Sprintf("inttest-login-regions-%d", stamp))
	cfg.Server.URL = "http://files.sesamefs.test"
	cfg.Auth.OIDC.RedirectURIs = append(cfg.Auth.OIDC.RedirectURIs, cfg.Server.URL+"/oauth/callback/")
	database := shareProjectionDBForTest(t)
	t.Cleanup(func() {
		if _, _, ok := oidcMappingForSubject(t, provider.server.URL, provider.identity.Subject); ok {
			deleteScopedTestOrganization(t, orgID)
		}
	})
	return &loginRegions{
		cfg: cfg, provider: provider, email: email,
		a: apipkg.NewLoginHandlerForTest(cfg, database),
		b: apipkg.NewLoginHandlerForTest(cfg, database),
		c: apipkg.NewLoginHandlerForTest(cfg, database),
	}
}

func loginRequest(region http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	var payload bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&payload).Encode(body)
	}
	req := httptest.NewRequest(method, target, &payload)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	region.ServeHTTP(rec, req)
	return rec
}

func loginJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("status=%d body=%s: %v", rec.Code, rec.Body.String(), err)
	}
	return out
}

// authorize is the browser at the identity provider. It returns the state.
func (r *loginRegions) authorize(t *testing.T, authorizationURL string) string {
	t.Helper()
	parsed, err := url.Parse(authorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	r.provider.nonce = parsed.Query().Get("nonce")
	state := parsed.Query().Get("state")
	if state == "" || r.provider.nonce == "" {
		t.Fatalf("authorization URL without state or nonce: %q", authorizationURL)
	}
	return state
}

func (r *loginRegions) startWebLogin(t *testing.T, region http.Handler) string {
	t.Helper()
	rec := loginRequest(region, http.MethodGet, "/api/v2.1/auth/oidc/login?redirect_uri="+url.QueryEscape(oidcProjectionTestRedirectURI), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login start: %d %s", rec.Code, rec.Body.String())
	}
	authorizationURL, _ := loginJSON(t, rec)["authorization_url"].(string)
	return r.authorize(t, authorizationURL)
}

func finishWebLogin(region http.Handler, state string) *httptest.ResponseRecorder {
	return loginRequest(region, http.MethodPost, "/api/v2.1/auth/oidc/callback", map[string]string{
		"code": "login-regions-code", "state": state, "redirect_uri": oidcProjectionTestRedirectURI,
	})
}

func TestWebLoginStartedInOneRegionFinishesInAnother(t *testing.T) {
	regions := newLoginRegions(t)
	state := regions.startWebLogin(t, regions.a)

	rec := finishWebLogin(regions.b, state)
	if rec.Code != http.StatusOK {
		t.Fatalf("callback in another region: %d %s", rec.Code, rec.Body.String())
	}
	if got := loginJSON(t, rec); got["email"] != regions.email || got["token"] == "" {
		t.Fatalf("login answer = %v", got)
	}
	for name, region := range map[string]http.Handler{"first": regions.a, "second": regions.b} {
		if rec := finishWebLogin(region, state); rec.Code != http.StatusUnauthorized {
			t.Errorf("the state was accepted again in the %s region: %d", name, rec.Code)
		}
	}
}

func TestWebLoginStateIsAcceptedOnceAcrossRegions(t *testing.T) {
	regions := newLoginRegions(t)
	state := regions.startWebLogin(t, regions.a)

	targets := []http.Handler{regions.a, regions.b, regions.c, regions.a, regions.b, regions.c}
	codes := make([]int, len(targets))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, region := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes[i] = finishWebLogin(region, state).Code
		}()
	}
	close(start)
	wg.Wait()
	accepted := 0
	for _, code := range codes {
		if code == http.StatusOK {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("one state was accepted %d times: %v", accepted, codes)
	}
}

func TestDesktopLoginReachesAClientThatPollsAnotherRegion(t *testing.T) {
	regions := newLoginRegions(t)
	rec := loginRequest(regions.a, http.MethodPost, "/api2/client-sso-link", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("client-sso-link: %d %s", rec.Code, rec.Body.String())
	}
	link, _ := loginJSON(t, rec)["link"].(string)
	path := strings.TrimPrefix(link, regions.cfg.Server.URL)
	token := strings.Trim(strings.TrimPrefix(path, "/client-sso/"), "/")
	if token == "" || token == path {
		t.Fatalf("unexpected link %q", link)
	}
	poll := "/api2/client-sso-link/" + token + "/"
	if got := loginJSON(t, loginRequest(regions.a, http.MethodGet, poll, nil)); got["status"] != "waiting" {
		t.Fatalf("before the login the poll answers %v", got)
	}

	rec = loginRequest(regions.b, http.MethodGet, path, nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("login page: %d %s", rec.Code, rec.Body.String())
	}
	state := regions.authorize(t, rec.Header().Get("Location"))
	rec = loginRequest(regions.c, http.MethodGet, "/oauth/callback/?code=login-regions-code&state="+url.QueryEscape(state), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("desktop callback: %d location=%q", rec.Code, rec.Header().Get("Location"))
	}

	// The client may lose an answer and poll again, in any region.
	var apiToken string
	for name, region := range map[string]http.Handler{"first": regions.a, "second": regions.b, "third": regions.c} {
		got := loginJSON(t, loginRequest(region, http.MethodGet, poll, nil))
		if got["status"] != "success" || got["username"] != regions.email {
			t.Fatalf("poll in the %s region = %v, want success", name, got)
		}
		apiToken, _ = got["apiToken"].(string)
	}
	sessions := authpkg.NewSessionManager(&regions.cfg.Auth.OIDC, shareProjectionDBForTest(t))
	if session, err := sessions.ValidateSession(apiToken); err != nil || session.Email != regions.email {
		t.Fatalf("the delivered token does not open a session: %v", err)
	}

	// The database, and its backups, must not hold what the client holds.
	iter := shareProjectionDBForTest(t).Session().Query(`SELECT key_hash, request, result, ttl(request), ttl(result) FROM pending_logins`).Iter()
	var keyHash string
	var request, result []byte
	var requestTTL, resultTTL *int
	rows := 0
	for iter.Scan(&keyHash, &request, &result, &requestTTL, &resultTTL) {
		rows++
		for name, secret := range map[string]string{"API token": apiToken, "link token": token, "state": state} {
			if strings.Contains(keyHash+string(request)+string(result), secret) {
				t.Errorf("pending_logins stores the %s", name)
			}
		}
		if (len(request) > 0 && requestTTL == nil) || (len(result) > 0 && resultTTL == nil) {
			t.Errorf("row %s does not expire", keyHash)
		}
	}
	if err := iter.Close(); err != nil || rows == 0 {
		t.Fatalf("pending_logins: rows=%d err=%v", rows, err)
	}
}

// When the link has expired the client can never receive the login, so the
// browser must not say that it worked.
func TestDesktopLoginWithAnUnknownLinkDoesNotReportSuccess(t *testing.T) {
	regions := newLoginRegions(t)
	token := strings.Repeat("0", 8) + strings.ReplaceAll(uuid.NewString(), "-", "")
	rec := loginRequest(regions.a, http.MethodGet, "/client-sso/"+token+"/", nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("login page: %d %s", rec.Code, rec.Body.String())
	}
	state := regions.authorize(t, rec.Header().Get("Location"))
	rec = loginRequest(regions.b, http.MethodGet, "/oauth/callback/?code=login-regions-code&state="+url.QueryEscape(state), nil)
	if location := rec.Header().Get("Location"); rec.Code != http.StatusFound || !strings.Contains(location, "error=auth_failed") {
		t.Fatalf("callback = %d location=%q, want the login error page", rec.Code, location)
	}
	if got := loginJSON(t, loginRequest(regions.a, http.MethodGet, "/api2/client-sso-link/"+token+"/", nil)); got["status"] != "waiting" {
		t.Fatalf("poll of an unknown link = %v", got)
	}
}
