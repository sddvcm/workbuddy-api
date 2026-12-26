package upstream

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"workbuddy-api/internal/auth"
)

// TestFetchModelsReasoningEfforts 目录声明的思考档位应透传；没有可选档位、
// 或 reasoning 形状异常的模型当作未声明，且不影响同一目录里的其他模型。
func TestFetchModelsReasoningEfforts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{
			"agents":[{"name":"cli","models":["glm-5.3-flash","auto","odd","plain"]}],
			"models":[
				{"id":"glm-5.3-flash","supportsReasoning":true,"maxInputTokens":1000000,
				 "reasoning":{"supportedEfforts":["low","high","max"],"defaultEffort":"high","summary":"auto"}},
				{"id":"auto","supportsReasoning":true,"reasoning":{"effort":"high","summary":"auto"}},
				{"id":"odd","reasoning":"high"},
				{"id":"plain"}
			]}}`)
	}))
	defer srv.Close()

	c := New()
	c.HTTP = srv.Client()
	c.ChatBaseCN = srv.URL
	models, err := c.FetchModels(&auth.Auth{AccessToken: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 4 {
		t.Fatalf("应返回 4 个模型，得到 %d", len(models))
	}
	if m := models[0]; !slices.Equal(m.ReasoningEfforts, []string{"low", "high", "max"}) ||
		m.DefaultReasoningEffort != "high" || m.ContextWindow != 1000000 {
		t.Errorf("档位解析错误: %+v", m)
	}
	for _, m := range models[1:] {
		if len(m.ReasoningEfforts) != 0 || m.DefaultReasoningEffort != "" {
			t.Errorf("%s 未声明档位，不应有值: %+v", m.ID, m)
		}
	}
}
