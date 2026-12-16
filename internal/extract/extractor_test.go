package extract

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qmemory/internal/ingest"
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
