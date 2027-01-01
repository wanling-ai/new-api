package router

import (
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestQAOpenAIRoutes(t *testing.T) {
	r := gin.New()
	SetRelayRouter(r)
	SetTaskPluginProtocolRouter(r)
	for _, p := range []string{"/v1/chat/completions", "/v1/responses"} {
		for _, id := range []string{"", "qa-local-id"} {
			req := httptest.NewRequest("POST", p, strings.NewReader("{}"))
			if id != "" {
				req.Header.Set("x-litellm-call-id", id)
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			t.Log(p, id, w.Code)
			require.Equal(t, 401, w.Code)
		}
	}
}
