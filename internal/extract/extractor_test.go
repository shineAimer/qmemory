package extract

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qmemory/internal/ingest"
	"qmemory/internal/store"
)

func TestVerifyQuoteAndAntiHallucination(t *testing.T) {
	corpus := "--- 第 1 轮 ---\n[2026-12-16 12:34:56] [用户]: 以后智能柜项目统一叫存取，不要叫借还。\n[助手结论]: 好的，部署完成，已将页面和接口说明统一改为存取。"

	if !VerifyQuote(corpus, "以后智能柜项目统一叫存取，不要叫借还") {
		t.Fatal("expected exact quote to pass VerifyQuote")
	}
	if !VerifyQuote(corpus, "部署完成") {
		t.Fatal("expected concise 4-Han verbatim quote to pass VerifyQuote")
	}
	if VerifyQuote(corpus, "短语") {
		t.Fatal("expected <4 Han quote to be rejected")
	}
	if VerifyQuote(corpus, "123456") || VerifyQuote(corpus, "123456 部署") || VerifyQuote(corpus, "20261216") {
		t.Fatal("expected timestamp/pure-digit spoofing quote to be rejected")
	}
	if VerifyQuote(corpus, "用户要求以后采用蓝色按钮视觉规范") {
		t.Fatal("expected fabricated quote to be rejected")
	}
}

func TestExtractorDropsFabricatedQuotesAndRedacts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"content": []map[string]string{
				{
					"type": "text",
					"text": `{"action":"save","brief":"确认智能柜术语为存取","items":[
						{"mode":"create","scope":"project","type":"correction","maturity":"confirmed","topic_key":"cabinet/terms","title":"术语统一为存取","conclusion":"使用存取而非借还 TOKEN=leak123","reason":"业务定义","excluded":"借还","quote":"统一叫存取，不要叫借还","tags":["术语"]},
						{"mode":"create","scope":"project","type":"rule","maturity":"confirmed","topic_key":"fake/rule","title":"瞎编卡片","conclusion":"不存在的规则","reason":"幻觉","excluded":"","quote":"这段原话在对话里根本不存在","tags":[]}
					]}`,
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	ext := NewExtractor(Config{
		Protocol: "anthropic",
		BaseURL:  srv.URL,
		APIKey:   "test",
		Model:    "test-model",
	})

	rec := &ingest.SessionRecord{
		SessionID: "s1",
		Source:    "codex",
		Turns: []ingest.Turn{
			{
				UserText:    "以后智能柜项目统一叫存取，不要叫借还。",
				FinalAnswer: "收到，已全部按存取术语对齐。",
			},
		},
	}

	res, err := ext.Extract(context.Background(), "locker-service", rec, nil)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if res.Action != "save" || len(res.Items) != 1 || res.DroppedQuote != 1 {
		t.Fatalf("expected 1 valid item and 1 dropped hallucination, got %+v", res)
	}
	if strings.Contains(res.Items[0].Conclusion, "leak123") {
		t.Fatalf("expected output redaction, got %s", res.Items[0].Conclusion)
	}
}

func TestBuildExtractionPromptHidesProfileCardsAndRedactsTopicKey(t *testing.T) {
	existing := []store.Card{
		{
			ID:         "DEC-old",
			Project:    "acme-app",
			TopicKey:   "rpc/sk-1234567890abcdef123456",
			Type:       store.TypeDecision,
			Title:      "默认超时90秒",
			Conclusion: "核心接口超时90秒 API_KEY=sk-abcdef1234567890abcdef",
		},
		{
			Project:    "personal",
			TopicKey:   "profile/comm-and-style",
			Type:       store.TypeRule,
			Title:      "协作沟通与反迎合偏好",
			Conclusion: "忙碌时直接给结论，严禁一味迎合",
		},
		{
			Project:    "personal",
			TopicKey:   "/PROFILE/env-and-role",
			Type:       store.TypeCorrection,
			Title:      "个人设备偏好",
			Conclusion: "偏好 macOS",
		},
	}

	prompt := buildExtractionPrompt("acme-app", "测试对话内容", existing)
	if !strings.Contains(prompt, "- [DEC-old] topic_key=rpc/") || !strings.Contains(prompt, "supersedes_id") {
		t.Fatalf("expected project card section in prompt:\n%s", prompt)
	}
	if strings.Contains(prompt, "profile/comm-and-style") || strings.Contains(prompt, "协作沟通与反迎合偏好") || strings.Contains(prompt, "env-and-role") {
		t.Fatalf("expected profile/* cards to be excluded from extraction prompt:\n%s", prompt)
	}
	if strings.Contains(prompt, "sk-1234567890abcdef123456") || strings.Contains(prompt, "sk-abcdef1234567890abcdef") {
		t.Fatalf("expected existing card secrets (including topic_key) to be redacted before entering prompt:\n%s", prompt)
	}
}

type fakeTimeoutErr struct{}

func (fakeTimeoutErr) Error() string   { return "dial tcp localhost:8080: i/o timeout" }
func (fakeTimeoutErr) Timeout() bool   { return true }
func (fakeTimeoutErr) Temporary() bool { return true }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestCallLLMTransientNetRetryAndNoRetryOnHTTP4xx(t *testing.T) {
	var attempts atomic.Int32
	ext := NewExtractor(Config{
		Protocol:     "anthropic",
		BaseURL:      "http://localhost:8080",
		APIKey:       "test",
		Model:        "test-model",
		RetryBackoff: 5 * time.Millisecond,
	})
	ext.client = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				return nil, fakeTimeoutErr{}
			}
			body := `{"content":[{"type":"text","text":"{\"action\":\"skip\",\"brief\":\"ok\",\"items\":[]}"}]}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	got, err := ext.callLLM(context.Background(), "m", "sys", "usr")
	if err != nil || !strings.Contains(got, `"skip"`) || attempts.Load() != 2 {
		t.Fatalf("expected 1 transient retry to succeed on attempt 2, got attempts=%d err=%v got=%q", attempts.Load(), err, got)
	}

	// HTTP 400 must NOT retry
	var badAttempts atomic.Int32
	ext.client = &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			badAttempts.Add(1)
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Body:       io.NopCloser(strings.NewReader("bad request")),
				Header:     make(http.Header),
			}, nil
		}),
	}
	if _, err := ext.callLLM(context.Background(), "m", "sys", "usr"); err == nil || badAttempts.Load() != 1 {
		t.Fatalf("expected HTTP 400 not to retry, got attempts=%d err=%v", badAttempts.Load(), err)
	}
}

func TestParseExtractionJSONRecovery(t *testing.T) {
	for _, tc := range []struct{ raw, action, brief string }{
		{"{\x00\"action\":\"skip\"}", "skip", ""},
		{"说明 {unrelated} \n```json\n" + `{"action":"SaVe","brief":"} \" {,]","items":[{"tags":["x",],},], }` + "\n```\n{tail}", "save", `} " {,]`},
		{"{\"action\":\"SKIP\",\"brief\":\"前\n中\t\x00后\"}", "skip", "前\n中\t\x00后"},
		{`{"action":"skip","brief":"\\","items":[]}`, "skip", `\`},
	} {
		got, err := parseExtractionJSON(tc.raw)
		if err != nil || got.Action != tc.action || got.Brief != tc.brief {
			t.Errorf("parse %q: got %+v err=%v", tc.raw, got, err)
		}
	}
	for _, bad := range []string{`{}`, `{"action":"delete"}`, `{"items":[{"action":"save"}]}`, `{"action":"skip"`, `{"action":"save","items":[,]}`, `{"action":"skip","brief":"\x"}`} {
		if got, err := parseExtractionJSON(bad); err == nil {
			t.Errorf("unexpectedly accepted %q: %+v", bad, got)
		}
	}
}

func TestCallLLMRetryClassification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		err    error
		want   int
	}{
		{"rate limit", 429, nil, 3}, {"server", 503, nil, 3}, {"client", 403, nil, 1},
		{"deadline", 0, context.DeadlineExceeded, 3}, {"eof", 0, io.EOF, 3},
		{"truncated", 0, io.ErrUnexpectedEOF, 3}, {"timeout", 0, fakeTimeoutErr{}, 3},
		{"cancel", 0, context.Canceled, 1}, {"permanent", 0, errors.New("invalid configuration"), 1},
	} {
		for _, protocol := range []string{"openai", "anthropic"} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				ext := NewExtractor(Config{Protocol: protocol, BaseURL: "http://localhost", RetryBackoff: time.Millisecond})
				attempts := 0
				ext.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
					attempts++
					if tc.err != nil {
						return nil, tc.err
					}
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader("error"))}, nil
				})
				_, err := ext.callLLM(context.Background(), "m", "sys", "user")
				if err == nil || attempts != tc.want {
					t.Fatalf("attempts=%d want %d err=%v", attempts, tc.want, err)
				}
			})
		}
	}
}

func TestExtractParseRetry(t *testing.T) {
	for _, tc := range []struct {
		name            string
		recover, cancel bool
	}{
		{"success", true, false}, {"exhausted", false, false}, {"cancel", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ext := NewExtractor(Config{BaseURL: "http://localhost", Model: "flash", MergeModel: "pro", RetryBackoff: time.Millisecond})
			calls := 0
			ext.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				data, err := io.ReadAll(req.Body)
				if err != nil || strings.Contains(string(data), "sk-secretproject") {
					t.Errorf("prompt redaction failed: %v", err)
				}
				content := `{"action":"invalid"}`
				if calls == 2 && tc.recover {
					content = `{"action":"SKIP","brief":"done"}`
				}
				if tc.cancel {
					cancel()
				}
				body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": content}}}})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			})
			got, err := ext.Extract(ctx, "sk-secretproject", &ingest.SessionRecord{Turns: []ingest.Turn{{UserText: "请记录这次已经确认的调整方案"}}}, nil)
			if tc.cancel {
				if !errors.Is(err, context.Canceled) || calls != 1 {
					t.Fatalf("calls=%d err=%v", calls, err)
				}
				return
			}
			if calls != 2 || (err == nil) != tc.recover || (err == nil && got.Brief != "done") {
				t.Fatalf("calls=%d got=%+v err=%v", calls, got, err)
			}
		})
	}
}

func TestCallLLMBackoffDeadline(t *testing.T) {
	ext := NewExtractor(Config{BaseURL: "http://localhost", RetryBackoff: time.Second})
	calls := 0
	ext.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, io.EOF
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := ext.callLLM(ctx, "m", "sys", "user")
	if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatalf("deadline during retry: calls=%d err=%v", calls, err)
	}
}

func TestExtractModelRouting(t *testing.T) {
	const (
		save    = `{"action":"save","model_used":"untrusted","items":[{"mode":"create","title":"超时规则","conclusion":"超时调整为三十秒","quote":"请求超时调整为三十秒"}]}`
		replace = `{"action":"save","items":[{"mode":"supersede","topic_key":"rpc/timeout","title":"超时规则","conclusion":"超时调整为三十秒","quote":"请求超时调整为三十秒"}]}`
		skip    = `{"action":"skip","brief":"保留原规则"}`
		bad     = `{"action":`
	)
	for _, tc := range []struct {
		name, merge     string
		replies, models []string
		action          string
	}{
		{"no merge", "", []string{replace}, []string{"flash"}, "save"},
		{"retry primary", "", []string{bad, save}, []string{"flash", "flash"}, "save"},
		{"normal", "pro", []string{save}, []string{"flash"}, "save"},
		{"same model", "flash", []string{replace}, []string{"flash"}, "save"},
		{"parse recovery", "pro", []string{bad, replace}, []string{"flash", "pro"}, "save"},
		{"review declines", "pro", []string{replace, skip}, []string{"flash", "pro"}, "skip"},
		{"review confirms", "pro", []string{replace, replace}, []string{"flash", "pro"}, "save"},
		{"review malformed", "pro", []string{replace, bad}, []string{"flash", "pro"}, ""},
		{"parse exhausted", "pro", []string{bad, bad}, []string{"flash", "pro"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ext := NewExtractor(Config{BaseURL: "http://localhost", Model: "flash", MergeModel: tc.merge, RetryBackoff: time.Millisecond})
			calls := 0
			ext.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls >= len(tc.models) {
					t.Fatal("unexpected extra request")
				}
				data, err := io.ReadAll(req.Body)
				if err != nil || strings.Contains(string(data), "sk-privateproject") {
					t.Fatalf("prompt redaction failed: %v", err)
				}
				var payload struct{ Model string }
				if err := json.Unmarshal(data, &payload); err != nil || payload.Model != tc.models[calls] {
					t.Errorf("request %d model=%q want %q err=%v", calls+1, payload.Model, tc.models[calls], err)
				}
				body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": tc.replies[calls]}}}})
				calls++
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
			})
			rec := &ingest.SessionRecord{Turns: []ingest.Turn{{UserText: "现在确认请求超时调整为三十秒。"}}}
			var cards []store.Card
			if tc.replies[0] != bad {
				cards = make([]store.Card, 20)
				cards[0] = store.Card{TopicKey: "rpc/timeout", Title: "超时规则", Conclusion: "默认六十秒"}
			}
			got, err := ext.Extract(t.Context(), "sk-privateproject", rec, cards)
			if calls != len(tc.models) {
				t.Fatalf("calls=%d want %d", calls, len(tc.models))
			}
			if tc.action == "" {
				if err == nil || got != nil {
					t.Fatalf("expected parse error without fallback to unreviewed items, got %+v err=%v", got, err)
				}
				return
			}
			if err != nil || got.Action != tc.action || got.ModelUsed != tc.models[calls-1] {
				t.Fatalf("result=%+v err=%v", got, err)
			}
		})
	}
}

func TestExtractCanceledBeforeRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ext := NewExtractor(Config{Model: "flash", MergeModel: "pro"})
	ext.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected request after cancellation")
		return nil, context.Canceled
	})
	rec := &ingest.SessionRecord{Turns: []ingest.Turn{{UserText: "现在确认请求超时调整为三十秒。"}}}
	if _, err := ext.Extract(ctx, "rpc", rec, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled, got %v", err)
	}
}

func TestExtractDropsOnlyProgressReports(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		items := []ExtractedItem{
			{Type: "decision", Title: "导出功能已完成", Conclusion: "导出功能已完成", Quote: "导出功能已完成"},
			{Type: "decision", Title: "虚构进度已完成", Conclusion: "虚构", Quote: "虚构功能已完成"},
		}
		if mixed {
			items = append(items, ExtractedItem{Type: "decision", Title: "解析器已落地", Conclusion: "解析器只处理本地文件", Excluded: "网络读取", Quote: "解析器只处理本地文件"})
		}
		raw, err := json.Marshal(ExtractionResult{Action: "save", Items: items})
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"content": []map[string]string{{"type": "text", "text": string(raw)}}})
		}))
		ext := NewExtractor(Config{Protocol: "anthropic", BaseURL: srv.URL})
		rec := &ingest.SessionRecord{Turns: []ingest.Turn{{UserText: "导出功能已完成，解析器只处理本地文件。"}}}
		got, err := ext.Extract(context.Background(), "app", rec, nil)
		srv.Close()
		if err != nil || got.DroppedNoise != 1 || got.DroppedQuote != 1 {
			t.Fatalf("unexpected counters %+v %v", got, err)
		}
		if mixed {
			if got.Action != "save" || len(got.Items) != 1 || got.Items[0].Excluded != "网络读取" {
				t.Fatalf("lost decision %+v", got)
			}
		} else if got.Action != "skip" || len(got.Items) != 0 {
			t.Fatalf("noise persisted %+v", got)
		}
	}
}

func TestConfigFromEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("QMEMORY_CONFIG", path)
	for _, key := range []string{"QMEMORY_LLM_PROTOCOL", "QMEMORY_LLM_BASE_URL", "QMEMORY_LLM_API_KEY", "QMEMORY_LLM_MODEL", "QMEMORY_MERGE_MODEL", "DEEPSEEK_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY"} {
		t.Setenv(key, "")
	}
	if cfg := ConfigFromEnv(); cfg.BaseURL != "" || cfg.APIKey != "" {
		t.Fatal("implicit endpoint or API key")
	}
	// Leave lower-priority keys set to verify provider selection order.
	for _, tc := range []struct{ env, protocol, base, model string }{
		{"ANTHROPIC_API_KEY", "anthropic", "https://api.anthropic.com", "claude-haiku-4-5"},
		{"OPENAI_API_KEY", "openai", "https://api.openai.com/v1", "gpt-4o-mini"},
		{"DEEPSEEK_API_KEY", "openai", "https://api.deepseek.com/v1", "deepseek-chat"},
	} {
		t.Setenv(tc.env, "  "+tc.env+" ")
		cfg := ConfigFromEnv()
		if cfg.Protocol != tc.protocol || cfg.BaseURL != tc.base || cfg.APIKey != tc.env || cfg.Model != tc.model {
			t.Fatalf("wrong provider defaults for %s", tc.env)
		}
	}
	clean, _ := ingest.Redact(`{"llm_base_url":"https://api.anthropic.com/","llm_protocol":"ANTHROPIC","llm_model":"primary","merge_model":"review"}`)
	if err := os.WriteFile(path, []byte(clean), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := ConfigFromEnv()
	if cfg.BaseURL != "https://api.anthropic.com" || cfg.Protocol != "anthropic" || cfg.Model != "primary" || cfg.MergeModel != "review" || cfg.APIKey != "ANTHROPIC_API_KEY" {
		t.Fatal("file settings did not override provider defaults")
	}
	t.Setenv("QMEMORY_LLM_BASE_URL", " https://example.invalid/v1/ ")
	if ConfigFromEnv().APIKey != "" {
		t.Fatal("vendor key passed to unrelated host")
	}
	t.Setenv("QMEMORY_LLM_PROTOCOL", " OpenAI ")
	t.Setenv("QMEMORY_LLM_MODEL", "custom")
	t.Setenv("QMEMORY_LLM_API_KEY", "dummy")
	t.Setenv("QMEMORY_MERGE_MODEL", "other")
	cfg = ConfigFromEnv()
	if cfg.BaseURL != "https://example.invalid/v1" || cfg.Protocol != "openai" || cfg.Model != "custom" || cfg.MergeModel != "other" || cfg.APIKey != "dummy" {
		t.Fatal("environment did not override file settings")
	}
}

func TestCallLLMConfigurationGuard(t *testing.T) {
	for _, tc := range []struct {
		base, key string
		allowed   bool
	}{
		{"", "", false},
		{"", "dummy", false},
		{"https://example.invalid", " ", false},
		{"http://localhost.example.invalid", "", false},
		{"http://localhost@example.invalid", "", false},
		{"http://127.0.0.2:8080", "", true},
		{"http://[::1]:8080", "", true},
		{"http://LOCALHOST", "", true},
		{"https://example.invalid", "dummy", true},
	} {
		ext := NewExtractor(Config{BaseURL: tc.base, APIKey: tc.key})
		calls := 0
		ext.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"ok"}}]}`))}, nil
		})
		got, err := ext.callLLM(t.Context(), "model", "sys", "user")
		if tc.allowed {
			if err != nil || got != "ok" || calls != 1 {
				t.Errorf("endpoint %q calls=%d err=%v", tc.base, calls, err)
			}
		} else if !errors.Is(err, ErrLLMNotConfigured) || calls != 0 {
			t.Errorf("unconfigured endpoint %q calls=%d err=%v", tc.base, calls, err)
		}
	}
}
