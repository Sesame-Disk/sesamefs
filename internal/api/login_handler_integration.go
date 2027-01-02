//go:build integration

package api

import (
	"net/http"
	"time"

	v2 "github.com/Sesame-Disk/sesamefs/internal/api/v2"
	"github.com/Sesame-Disk/sesamefs/internal/config"
	"github.com/Sesame-Disk/sesamefs/internal/db"
	"github.com/Sesame-Disk/sesamefs/internal/middleware"
	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"
)

// NewLoginHandlerForTest serves the real login routes, web and desktop, with the
// state of one backend process. Two of them stand for two regions. The identity
// provider may be on a private address.
func NewLoginHandlerForTest(cfg *config.Config, database *db.DB) http.Handler {
	s := &Server{
		config:          cfg,
		db:              database,
		authHandler:     v2.NewAuthHandler(database, cfg),
		ssoStore:        newClientSSOStore(database, cfg),
		authRateLimiter: middleware.NewRateLimiter(rate.Every(time.Millisecond), 1000),
		router:          gin.New(),
	}
	s.authHandler.GetOIDCClient().AllowPrivateIPsForTesting()
	s.registerCoreRoutes()
	s.registerClientSSORoutes(s.router.Group("/api2"))
	web := v2.RegisterAuthRoutes(s.router.Group("/api/v2.1"), database, cfg, s.loginStartRateLimiter.Limit(), s.authRateLimiter.Limit())
	web.GetOIDCClient().AllowPrivateIPsForTesting()
	return s.router
}
