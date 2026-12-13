/*
Copyright 2026 LedgerForge Contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/devaccuracy/ledgerforge/api/middleware"
	"github.com/devaccuracy/ledgerforge/config"
	"github.com/devaccuracy/ledgerforge/internal/apierror"
	"github.com/devaccuracy/ledgerforge/model"
	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

type mcpHeaderRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h *mcpHeaderRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range h.headers {
		clone.Header.Set(k, v)
	}
	return h.base.RoundTrip(clone)
}

func connectRemoteMCP(t *testing.T, endpoint string, headers map[string]string) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	httpClient := &http.Client{
		Transport: &mcpHeaderRoundTripper{
			base:    http.DefaultTransport,
			headers: headers,
		},
	}
	transport := &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "ledgerforge-api-mcp-test", Version: "test"}, nil)
	session, err := client.Connect(ctx, transport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestMCPDisabledByDefaultReturns404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	config.MockConfig(&config.Configuration{
		DataSource: config.DataSourceConfig{Dns: "postgres://localhost/test"},
		Redis:      config.RedisConfig{Dns: "localhost:6379"},
		Server:     config.ServerConfig{Secure: false},
		MCP:        config.MCPConfig{Enabled: false, Path: "/mcp"},
	})

	a := &Api{
		router: gin.New(),
		auth:   middleware.NewAuthMiddleware(nil),
	}
	router := a.Router()

	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestMCPEndpointRejectsUnauthenticatedWhenSecure(t *testing.T) {
	gin.SetMode(gin.TestMode)
	config.MockConfig(&config.Configuration{
		DataSource: config.DataSourceConfig{Dns: "postgres://localhost/test"},
		Redis:      config.RedisConfig{Dns: "localhost:6379"},
		Server:     config.ServerConfig{Secure: true, SecretKey: "mcp-unit-master"},
		MCP:        config.MCPConfig{Enabled: true, Path: "/mcp"},
	})

	router := gin.New()
	router.Use(middleware.NewAuthMiddleware(nil).Authenticate())
	router.POST("/mcp", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	// Missing credentials -> 401 AUTH_MISSING_API_KEY.
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusUnauthorized, w.Code)
	_, detail := decodeDetail(t, w)
	require.Equal(t, apierror.ErrAuthMissingAPIKey, detail.Code)

	// Invalid Bearer token -> 401 AUTH_INVALID_API_KEY.
	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer invalid-token")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusUnauthorized, w.Code)
	_, detail = decodeDetail(t, w)
	require.Equal(t, apierror.ErrAuthInvalidAPIKey, detail.Code)

	// Master key via Authorization: Bearer succeeds.
	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer mcp-unit-master")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	// Trailing slash on MCP path still matches MCP auth rules (Bearer accepted).
	router.POST("/mcp/", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	req = httptest.NewRequest(http.MethodPost, "/mcp/", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer mcp-unit-master")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
}

func TestMCPPathFromConfigNormalization(t *testing.T) {
	path, err := mcpPathFromConfig(&config.Configuration{MCP: config.MCPConfig{Path: "  api/mcp/ "}})
	require.NoError(t, err)
	require.Equal(t, "/api/mcp", path)

	_, err = mcpPathFromConfig(&config.Configuration{MCP: config.MCPConfig{Path: "/health"}})
	require.Error(t, err)
}

func TestRemoteStreamableHTTPMCPAuthScopesAndPolicy(t *testing.T) {
	router, service, _ := setupRouterWithConfig(t, func(c *config.Configuration) {
		c.Server.Secure = true
		c.Server.SecretKey = "mcp-http-master"
		c.Transaction.LockDuration = 30 * time.Second
		c.MCP = config.MCPConfig{
			Enabled:     true,
			Path:        "/mcp",
			AllowWrites: true,
		}
	})

	ctx := context.Background()
	owner := model.GenerateUUIDWithSuffix("owner")
	agent, err := service.CreateAPIKey(ctx, "mcp-agent", owner, []string{"ledgers:read", "balances:read", "transactions:read", "transactions:write"}, time.Now().Add(time.Hour))
	require.NoError(t, err)
	readonly, err := service.CreateAPIKey(ctx, "mcp-readonly", owner, []string{"ledgers:read", "balances:read"}, time.Now().Add(time.Hour))
	require.NoError(t, err)

	source, err := service.CreateBalance(ctx, model.Balance{Currency: "USD", LedgerID: "general_ledger_id"})
	require.NoError(t, err)
	destination, err := service.CreateBalance(ctx, model.Balance{Currency: "USD", LedgerID: "general_ledger_id"})
	require.NoError(t, err)

	// Attach spending policy to agent key via master HTTP call.
	polBody, err := json.Marshal(model.KeyPolicy{
		Rules: []model.SpendingRule{{
			Currency:       "USD",
			Precision:      100,
			MaxTransaction: "50",
			DailyLimit:     "100",
		}},
	})
	require.NoError(t, err)
	polReq := httptest.NewRequest(http.MethodPut, "/policies/"+agent.APIKeyID, bytes.NewReader(polBody))
	polReq.Header.Set("Content-Type", "application/json")
	polReq.Header.Set("X-LedgerForge-Key", "mcp-http-master")
	polResp := httptest.NewRecorder()
	router.ServeHTTP(polResp, polReq)
	require.Equal(t, http.StatusOK, polResp.Code, polResp.Body.String())

	srv := httptest.NewServer(router)
	defer srv.Close()
	endpoint := srv.URL + "/mcp"

	// 1. Unauthenticated request is rejected with 401.
	unauthResp, err := http.Post(endpoint, "application/json", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	require.NoError(t, err)
	_ = unauthResp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, unauthResp.StatusCode)

	// 2. Connect with Authorization: Bearer <agent.Key>.
	agentSession := connectRemoteMCP(t, endpoint, map[string]string{
		"Authorization": "Bearer " + agent.Key,
	})

	res, err := agentSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ledgerforge_effective_policy",
		Arguments: map[string]any{},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, agent.APIKeyID)

	res, err = agentSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ledgerforge_list_ledgers",
		Arguments: map[string]any{"limit": 5},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)

	// Preview transfer within policy limit.
	res, err = agentSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "ledgerforge_preview_transfer",
		Arguments: map[string]any{
			"source_balance_id":      source.BalanceID,
			"destination_balance_id": destination.BalanceID,
			"amount_minor":           "25",
			"currency":               "USD",
			"currency_multiplier":    100,
			"allow_overdraft":        true,
		},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, `"would_apply":true`)

	// Transfer exceeding max_transaction is denied with structured POL_MAX_TXN_EXCEEDED.
	res, err = agentSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "ledgerforge_transfer_funds",
		Arguments: map[string]any{
			"source_balance_id":      source.BalanceID,
			"destination_balance_id": destination.BalanceID,
			"amount_minor":           "75",
			"currency":               "USD",
			"currency_multiplier":    100,
			"reference":              model.GenerateUUIDWithSuffix("mcp_over_max"),
			"allow_overdraft":        true,
			"process_immediately":    true,
			"confirm":                true,
		},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, string(apierror.ErrPolMaxTxnExceeded))

	// 3. Connect with X-LedgerForge-Key: <readonly.Key> and verify scope enforcement.
	roSession := connectRemoteMCP(t, endpoint, map[string]string{
		"X-LedgerForge-Key": readonly.Key,
	})

	res, err = roSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ledgerforge_list_ledgers",
		Arguments: map[string]any{"limit": 5},
	})
	require.NoError(t, err)
	require.False(t, res.IsError)

	res, err = roSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "ledgerforge_transfer_funds",
		Arguments: map[string]any{
			"source_balance_id":      source.BalanceID,
			"destination_balance_id": destination.BalanceID,
			"amount_minor":           "10",
			"currency":               "USD",
			"currency_multiplier":    100,
			"reference":              model.GenerateUUIDWithSuffix("mcp_ro_denied"),
			"confirm":                true,
		},
	})
	require.NoError(t, err)
	require.True(t, res.IsError)
	require.Contains(t, res.Content[0].(*mcp.TextContent).Text, "lacks transactions:write")
}
