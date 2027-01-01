package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// streamTerminalHTTPUpstream returns a canned SSE body for the OpenAI Responses
// upstream so the Anthropic Messages stream path can be exercised without a
// real upstream call.
type streamTerminalHTTPUpstream struct {
	service.HTTPUpstream
	body string
}

func (u *streamTerminalHTTPUpstream) Do(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
			"X-Request-Id": []string{"rid_stream_terminal_test"},
		},
		Body: io.NopCloser(strings.NewReader(u.body)),
	}, nil
}

func newStreamTerminalTestHandler(upstreamBody string) (*OpenAIGatewayHandler, *service.APIKey, *service.Group) {
	groupID := int64(4391)
	account := service.Account{
		ID:          4391,
		Name:        "openai-oauth-stream-terminal",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusActive,
		Schedulable: true,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acc",
		},
	}
	accountRepo := &openAIWSFailoverHandlerAccountRepoStub{accounts: []service.Account{account}}
	upstream := &streamTerminalHTTPUpstream{body: upstreamBody}

	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Default.RateMultiplier = 1
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.MaxAccountSwitches = 3

	gatewaySvc := service.NewOpenAIGatewayService(
		accountRepo,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		cfg,
		nil,
		nil,
		nil,
		nil,
		nil,
		upstream,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
	)
	billingCacheSvc := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	cache := &concurrencyCacheMock{
		acquireUserSlotFn: func(_ context.Context, _ int64, _ int, _ string) (bool, error) {
			return true, nil
		},
		acquireAccountSlotFn: func(_ context.Context, _ int64, _ int, _ string) (bool, error) {
			return true, nil
		},
	}
	h := &OpenAIGatewayHandler{
		gatewayService:      gatewaySvc,
		billingCacheService: billingCacheSvc,
		apiKeyService:       &service.APIKeyService{},
		concurrencyHelper:   NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatComment, time.Second),
		maxAccountSwitches:  3,
	}
	apiKey := &service.APIKey{
		ID:      4391,
		GroupID: &groupID,
		User:    &service.User{ID: 4391, Status: service.StatusActive},
		Group: &service.Group{
			ID:                    groupID,
			Platform:              service.PlatformOpenAI,
			Status:                service.StatusActive,
			AllowMessagesDispatch: true,
		},
	}
	return h, apiKey, apiKey.Group
}

func newStreamTerminalMessagesContext(t *testing.T, apiKey *service.APIKey) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := []byte(`{"model":"gpt-5.4","max_tokens":16,"messages":[{"role":"user","content":"hello"}],"stream":true}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(middleware2.ContextKeyAPIKey), apiKey)
	c.Set(string(middleware2.ContextKeyUser), middleware2.AuthSubject{UserID: apiKey.User.ID, Concurrency: 1})
	return c, rec
}

func parseAnthropicTerminalErrorFrame(t *testing.T, frame string) map[string]any {
	t.Helper()
	require.True(t, strings.HasPrefix(frame, "event: error\ndata: "), "got frame: %q", frame)

	payload := strings.TrimSuffix(strings.TrimPrefix(frame, "event: error\ndata: "), "\n\n")
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(payload), &parsed), "invalid error frame JSON: %s", payload)
	require.Equal(t, "error", parsed["type"])

	errObj, ok := parsed["error"].(map[string]any)
	require.True(t, ok, "error object missing")
	return errObj
}

// Once SSE headers and partial events are committed, a mid-stream failure must
// still append a terminal Anthropic error frame instead of closing a truncated stream.
func TestOpenAIGatewayMessages_AbnormalUpstreamTerminationAppendsTerminalSSE(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_partial","model":"gpt-5.4","status":"in_progress","output":[]}}`,
		"",
		`data: {"type":"response.output_text.delta","delta":"partial"}`,
		"",
	}, "\n")
	h, apiKey, _ := newStreamTerminalTestHandler(upstreamBody)
	c, rec := newStreamTerminalMessagesContext(t, apiKey)

	h.Messages(c)

	body := rec.Body.String()
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, body, "event: message_start")
	require.Contains(t, body, "partial")
	require.True(t, strings.HasSuffix(body, "\n\n"), "stream must end with a complete SSE frame")
	require.Equal(t, 1, strings.Count(body, "event: error\n"), "must append exactly one terminal error frame")

	frames := strings.Split(strings.TrimSuffix(body, "\n\n"), "\n\n")
	require.NotEmpty(t, frames)
	errObj := parseAnthropicTerminalErrorFrame(t, frames[len(frames)-1])
	require.Equal(t, "api_error", errObj["type"])
	require.Equal(t, "Upstream request failed", errObj["message"])
}

// A normally terminated upstream stream must remain unchanged: it ends with
// message_stop and must not get an extra error frame appended.
func TestOpenAIGatewayMessages_NormalUpstreamCompletionKeepsTerminalFrame(t *testing.T) {
	upstreamBody := strings.Join([]string{
		`data: {"type":"response.created","response":{"id":"resp_complete","model":"gpt-5.4","status":"in_progress","output":[]}}`,
		"",
		`data: {"type":"response.output_text.delta","delta":"ok"}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_complete","object":"response","model":"gpt-5.4","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":9,"output_tokens":4,"total_tokens":13}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	h, apiKey, _ := newStreamTerminalTestHandler(upstreamBody)
	c, rec := newStreamTerminalMessagesContext(t, apiKey)

	h.Messages(c)

	body := rec.Body.String()
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, body, "event: message_stop")
	require.NotContains(t, body, "event: error")
	require.True(t, strings.HasSuffix(body, "\n\n"))
}

func TestOpenAIGatewayEnsureAnthropicErrorResponse_CommittedSSEAppendsTerminalError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.WriteHeader(http.StatusOK)
	partial := "event: message_start\ndata: {\"type\":\"message_start\"}\n\n"
	_, err := c.Writer.Write([]byte(partial))
	require.NoError(t, err)

	h := &OpenAIGatewayHandler{}
	require.True(t, h.ensureAnthropicErrorResponse(c, false))

	body := rec.Body.String()
	require.True(t, strings.HasPrefix(body, partial))
	require.Equal(t, 1, strings.Count(body, "event: error\n"))
	tail := strings.TrimPrefix(body, partial)
	errObj := parseAnthropicTerminalErrorFrame(t, tail)
	require.Equal(t, "api_error", errObj["type"])
}

func TestOpenAIGatewayEnsureAnthropicErrorResponse_CommittedJSONIsNotCorrupted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	existing := `{"type":"error","error":{"type":"api_error","message":"already written"}}`
	c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	c.Writer.WriteHeader(http.StatusBadGateway)
	_, err := c.Writer.Write([]byte(existing))
	require.NoError(t, err)

	h := &OpenAIGatewayHandler{}
	require.False(t, h.ensureAnthropicErrorResponse(c, false))
	require.Equal(t, existing, rec.Body.String())
}

func TestOpenAIGatewayEnsureAnthropicErrorResponse_SkipsCyberPolicyAlreadyWritten(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.WriteHeader(http.StatusOK)
	existing := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"blocked\"}}\n\n"
	_, err := c.Writer.Write([]byte(existing))
	require.NoError(t, err)
	service.MarkOpsCyberPolicy(c, service.CyberPolicyMark{Message: "blocked", UpstreamStatus: http.StatusOK})

	h := &OpenAIGatewayHandler{}
	require.False(t, h.ensureAnthropicErrorResponse(c, false))
	require.Equal(t, existing, rec.Body.String())
}
