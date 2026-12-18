package extract

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
		Model:    "deepseek/deepseek-flash",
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
	if !strings.Contains(prompt, "【当前项目已有活跃知识卡】") {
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

func (fakeTimeoutErr) Error() string   { return "dial tcp 127.0.0.1:3425: i/o timeout" }
func (fakeTimeoutErr) Timeout() bool   { return true }
func (fakeTimeoutErr) Temporary() bool { return true }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestCallLLMTransientNetRetryAndNoRetryOnHTTP4xx(t *testing.T) {
	var attempts atomic.Int32
	ext := NewExtractor(Config{
		Protocol:     "anthropic",
		BaseURL:      "http://127.0.0.1:3425",
		APIKey:       "test",
		Model:        "deepseek/deepseek-flash",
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
