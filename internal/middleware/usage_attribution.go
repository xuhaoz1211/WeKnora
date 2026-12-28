package middleware

import (
	"net/http"
	"os"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/usage"
	"github.com/gin-gonic/gin"
)

const HomeClawUsageAttributionSecretEnv = "HOMECLAW_USAGE_ATTRIBUTION_SECRET"

// HomeClawUsageAttribution verifies the sealed per-operation ticket on the
// server-to-server API. It is intentionally unavailable to JWT/browser and
// scoped-key callers: none of them may choose which HomeClaw member is charged.
// Requests without the header remain native WeKnora operations and are later
// exported as tenant-public consumption.
func HomeClawUsageAttribution() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header(usage.HomeClawModelGatewayCapabilityHeader, usage.HomeClawModelGatewayCapability)
		ticket := c.GetHeader(usage.AttributionHeader)
		if ticket == "" {
			c.Next()
			return
		}
		ctx := c.Request.Context()
		scope, ok := types.TenantAPIKeyScopeFromContext(ctx)
		tenantID, tenantOK := types.TenantIDFromContext(ctx)
		secret := os.Getenv(HomeClawUsageAttributionSecretEnv)
		if !ok || scope.IsPlatform() || !scope.FullAccess || !tenantOK || secret == "" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": "Forbidden: a full-access tenant integration is required for usage attribution",
			})
			return
		}
		attribution, err := usage.VerifyAttribution(ticket, secret, tenantID, time.Now().UTC())
		if err != nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": "Forbidden: invalid or expired usage attribution",
			})
			return
		}
		// The correlation header is honored only when it repeats the verified
		// operation ID exactly. The check runs strictly after ticket
		// verification, so a native/JWT/scoped/platform request can never pick
		// up identity from this header; a mismatch means the two presented
		// identities disagree and neither is trusted.
		if requestID := c.GetHeader(usage.HomeClawRequestIDHeader); requestID != "" &&
			requestID != attribution.OperationID {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": "Forbidden: X-HomeClaw-Request-Id does not match the usage attribution operation",
			})
			return
		}
		c.Request = c.Request.WithContext(usage.WithAttribution(ctx, attribution))
		c.Next()
	}
}
