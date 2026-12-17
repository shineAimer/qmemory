package extract

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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

func TestBuildExtractionPromptPartitionsAndPrioritizesPersonalProfile(t *testing.T) {
	var existing []store.Card
	existing = append(existing, store.Card{
		Project:    "acme-app",
		TopicKey:   "rpc/timeout",
		Type:       store.TypeDecision,
		Title:      "默认超时90秒",
		Conclusion: "核心接口超时90秒 API_KEY=sk-1234567890abcdef123456",
	})
	for i := 0; i < 16; i++ {
		existing = append(existing, store.Card{
			Project:    "personal",
			TopicKey:   fmt.Sprintf("rule/extra-%02d", i),
			Type:       store.TypeRule,
			Title:      fmt.Sprintf("普通全局规则%02d", i),
			Conclusion: "普通规则内容",
		})
	}
	existing = append(existing, store.Card{
		Project:    "personal",
		TopicKey:   "profile/comm-and-style",
		Type:       store.TypeRule,
		Title:      "沟通节奏与反迎合",
		Conclusion: "忙碌时直接给结论，禁止一味迎合",
	})
	existing = append(existing, store.Card{
		Project:    "personal",
		TopicKey:   "profile/sk-1234567890abcdef123456",
		Type:       store.TypeRule,
		Title:      "异常键脱敏测试",
		Conclusion: "验证 topic_key 也会经过脱敏",
	})

	prompt := buildExtractionPrompt("acme-app", "测试对话内容", existing)
	if !strings.Contains(prompt, "【当前项目已有活跃知识卡】") || !strings.Contains(prompt, "【已有全局个人画像/习惯卡】") {
		t.Fatalf("expected both project and personal sections in prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "topic_key=rpc/timeout") {
		t.Fatalf("expected project card in prompt")
	}
	if !strings.Contains(prompt, "topic_key=profile/comm-and-style") {
		t.Fatalf("expected profile/* card to be prioritized within 15-card personal cap")
	}
	if strings.Contains(prompt, "sk-1234567890abcdef123456") {
		t.Fatalf("expected existing card secrets (including topic_key) to be redacted before entering prompt:\n%s", prompt)
	}

	personalPrompt := buildExtractionPrompt("personal", "测试对话内容", existing[1:])
	if strings.Contains(personalPrompt, "【已有全局个人画像/习惯卡】") {
		t.Fatalf("did not expect duplicate personal section when project is personal")
	}
	if !strings.Contains(personalPrompt, "topic_key=profile/comm-and-style") {
		t.Fatalf("expected profile card in personal prompt")
	}
}
