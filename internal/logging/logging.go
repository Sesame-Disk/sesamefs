package logging

import (
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// Setup configures the default slog logger.
// In dev mode, uses human-readable text output.
// In production, uses structured JSON output to stdout.
func Setup(devMode bool) {
	var handler slog.Handler
	if devMode {
		handler = slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		})
	} else {
		handler = slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
			Level: slog.LevelInfo,
		})
	}
	slog.SetDefault(slog.New(handler))
}

// redactLoginToken hides the token of a desktop login, which is in the path or in
// the query of these routes. Whoever has it can ask for the result of the login.
func redactLoginToken(path, query string) (string, string) {
	for _, route := range []string{"/client-sso", "/api2/client-sso-link", "/oauth/login"} {
		rest, ok := strings.CutPrefix(path, route)
		if !ok || (rest != "" && rest[0] != '/') {
			continue
		}
		if strings.Trim(rest, "/") != "" {
			path = route + "/REDACTED"
		}
		if query != "" {
			query = "REDACTED"
		}
		break
	}
	return path, query
}

// GinMiddleware returns a gin middleware that logs requests using slog.
func GinMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		path := c.Request.URL.Path
		query := c.Request.URL.RawQuery
		path, query = redactLoginToken(path, query)

		c.Next()

		latency := time.Since(start)
		status := c.Writer.Status()

		attrs := []slog.Attr{
			slog.String("method", c.Request.Method),
			slog.String("path", path),
			slog.Int("status", status),
			slog.Duration("latency", latency),
			slog.String("client_ip", c.ClientIP()),
			slog.Int("body_size", c.Writer.Size()),
		}
		if query != "" {
			attrs = append(attrs, slog.String("query", query))
		}
		if len(c.Errors) > 0 {
			attrs = append(attrs, slog.String("errors", c.Errors.ByType(gin.ErrorTypePrivate).String()))
		}

		msg := "request"
		level := slog.LevelInfo
		if status >= 500 {
			level = slog.LevelError
		} else if status >= 400 {
			level = slog.LevelWarn
		}

		logger := slog.Default()
		logger.LogAttrs(c.Request.Context(), level, msg, attrs...)
	}
}
