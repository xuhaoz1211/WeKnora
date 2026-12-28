package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/usage"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHomeClawUsageAttributionAccessAndTenantBinding(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const secret = "middleware-attribution-test-secret"
	t.Setenv(HomeClawUsageAttributionSecretEnv, secret)
	now := time.Now().UTC()
	ticket, err := usage.SealAttribution(&usage.Attribution{TenantID: 7, TicketID: "ticket-1",
		OrganizationID: "org-1", AccountID: "account-1", OperationID: "operation-1",
		OperationType: "knowledge_search", IssuedAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Minute)}, secret)
	require.NoError(t, err)

	cases := []struct {
		name       string
		scope      *types.TenantAPIKeyScope
		header     string
		wantStatus int
		wantUser   string
	}{
		{name: "full access accepted", scope: &types.TenantAPIKeyScope{FullAccess: true}, header: ticket,
			wantStatus: http.StatusOK, wantUser: "account-1"},
		{name: "scoped key cannot choose member", scope: &types.TenantAPIKeyScope{FullAccess: false}, header: ticket,
			wantStatus: http.StatusForbidden},
		{name: "browser JWT cannot choose member", header: ticket, wantStatus: http.StatusForbidden},
		{name: "platform integration cannot choose member", scope: &types.TenantAPIKeyScope{FullAccess: true,
			ScopeType: types.APIKeyScopePlatform}, header: ticket, wantStatus: http.StatusForbidden},
		{name: "tampered ticket rejected", scope: &types.TenantAPIKeyScope{FullAccess: true},
			header: ticket[:len(ticket)-2] + "xx", wantStatus: http.StatusForbidden},
		{name: "missing header remains native public", scope: &types.TenantAPIKeyScope{FullAccess: true},
			wantStatus: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := gin.New()
			router.Use(func(c *gin.Context) {
				ctx := context.WithValue(c.Request.Context(), types.TenantIDContextKey, uint64(7))
				if tc.scope != nil {
					ctx = types.WithTenantAPIKeyScope(ctx, *tc.scope)
				}
				c.Request = c.Request.WithContext(ctx)
				c.Next()
			}, HomeClawUsageAttribution())
			router.GET("/", func(c *gin.Context) {
				attribution := usage.AttributionFromContext(c.Request.Context())
				if attribution == nil {
					c.Status(http.StatusOK)
					return
				}
				c.JSON(http.StatusOK, gin.H{"account": attribution.AccountID, "organization": attribution.OrganizationID})
			})
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.header != "" {
				request.Header.Set(usage.AttributionHeader, tc.header)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			assert.Equal(t, tc.wantStatus, response.Code)
			assert.Equal(t, usage.HomeClawModelGatewayCapability,
				response.Header().Get(usage.HomeClawModelGatewayCapabilityHeader))
			if tc.wantUser != "" {
				assert.Contains(t, response.Body.String(), tc.wantUser)
				assert.Contains(t, response.Body.String(), "org-1")
			}
		})
	}
}

func TestHomeClawUsageAttributionBindsRequestIDHeaderToOperationID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const secret = "middleware-attribution-test-secret"
	t.Setenv(HomeClawUsageAttributionSecretEnv, secret)
	now := time.Now().UTC()
	ticket, err := usage.SealAttribution(&usage.Attribution{TenantID: 7, TicketID: "ticket-req",
		OrganizationID: "org-1", AccountID: "account-1", OperationID: "operation-1",
		OperationType: "knowledge_search", IssuedAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Minute)}, secret)
	require.NoError(t, err)

	cases := []struct {
		name       string
		scope      *types.TenantAPIKeyScope
		ticket     string
		requestID  string
		wantStatus int
	}{
		// The handler answers 418 once a verified attribution reached the
		// context, so wantStatus pins both the accept/reject decision and
		// whether the request was allowed to carry an identity.
		{name: "matching request id accepted", scope: &types.TenantAPIKeyScope{FullAccess: true},
			ticket: ticket, requestID: "operation-1", wantStatus: http.StatusTeapot},
		{name: "mismatched request id rejected", scope: &types.TenantAPIKeyScope{FullAccess: true},
			ticket: ticket, requestID: "operation-other", wantStatus: http.StatusForbidden},
		{name: "native request without ticket never self-reports", scope: &types.TenantAPIKeyScope{FullAccess: true},
			requestID: "operation-1", wantStatus: http.StatusOK},
		{name: "browser JWT with request id but no ticket stays native", requestID: "operation-1",
			wantStatus: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := gin.New()
			router.Use(func(c *gin.Context) {
				ctx := context.WithValue(c.Request.Context(), types.TenantIDContextKey, uint64(7))
				if tc.scope != nil {
					ctx = types.WithTenantAPIKeyScope(ctx, *tc.scope)
				}
				c.Request = c.Request.WithContext(ctx)
				c.Next()
			}, HomeClawUsageAttribution())
			router.GET("/", func(c *gin.Context) {
				if usage.AttributionFromContext(c.Request.Context()) != nil {
					c.Status(http.StatusTeapot)
					return
				}
				c.Status(http.StatusOK)
			})
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.ticket != "" {
				request.Header.Set(usage.AttributionHeader, tc.ticket)
			}
			if tc.requestID != "" {
				request.Header.Set(usage.HomeClawRequestIDHeader, tc.requestID)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			assert.Equal(t, tc.wantStatus, response.Code)
		})
	}
}

func TestHomeClawUsageAttributionRejectsCrossTenantAndMissingSecret(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const secret = "middleware-attribution-test-secret"
	now := time.Now().UTC()
	ticket, err := usage.SealAttribution(&usage.Attribution{TenantID: 8, TicketID: "ticket-cross",
		OrganizationID: "org-other", OperationID: "operation-cross", OperationType: "test",
		IssuedAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Minute)}, secret)
	require.NoError(t, err)
	for _, configuredSecret := range []string{secret, ""} {
		t.Setenv(HomeClawUsageAttributionSecretEnv, configuredSecret)
		router := gin.New()
		router.Use(func(c *gin.Context) {
			ctx := context.WithValue(c.Request.Context(), types.TenantIDContextKey, uint64(7))
			c.Request = c.Request.WithContext(types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{FullAccess: true}))
			c.Next()
		}, HomeClawUsageAttribution())
		router.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.Header.Set(usage.AttributionHeader, ticket)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		assert.Equal(t, http.StatusForbidden, response.Code)
	}
}
