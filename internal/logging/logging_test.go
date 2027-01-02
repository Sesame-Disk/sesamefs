package logging

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRequestLogHidesDesktopLoginTokens(t *testing.T) {
	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(GinMiddleware())

	const token = "0123456789abcdef0123456789abcdef01234567"
	for _, target := range []string{
		"/client-sso/" + token + "/",
		"/client-sso/" + token,
		"/client-sso/?token=" + token,
		"/oauth/login/?token=" + token,
		"/api2/client-sso-link/" + token + "/",
		"/api2/client-sso-link/?token=" + token + "/",
	} {
		out.Reset()
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", target, nil))
		if line := out.String(); strings.Contains(line, token) || !strings.Contains(line, "REDACTED") {
			t.Errorf("%s is logged as %s", target, line)
		}
	}

	out.Reset()
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/api2/repos/abc/?p=/docs", nil))
	if line := out.String(); !strings.Contains(line, "path=/api2/repos/abc/") || !strings.Contains(line, "/docs") {
		t.Errorf("another route is logged as %s", line)
	}
}
