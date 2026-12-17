package extract

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"

	"qmemory/internal/ingest"
	"qmemory/internal/store"
)

// Config controls the LLM extraction backend (supports Anthropic Messages API & OpenAI Chat Completions).
type Config struct {
	Protocol   string // "anthropic" or "openai"
	BaseURL    string
	APIKey     string
	Model      string
	MergeModel string
	Timeout    time.Duration
}

// ConfigFromEnv loads extraction config, defaulting to the local Magpie DeepSeek Flash gateway (127.0.0.1:3425)
// or official DeepSeek OpenAI API if DEEPSEEK_API_KEY is set.
func ConfigFromEnv() Config {
	proto := strings.ToLower(strings.TrimSpace(os.Getenv("QMEMORY_LLM_PROTOCOL")))
	base := strings.TrimSpace(os.Getenv("QMEMORY_LLM_BASE_URL"))
	key := strings.TrimSpace(os.Getenv("QMEMORY_LLM_API_KEY"))
	model := strings.TrimSpace(os.Getenv("QMEMORY_LLM_MODEL"))
	mergeModel := strings.TrimSpace(os.Getenv("QMEMORY_MERGE_MODEL"))

	if key == "" {
		key = strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY"))
		if key != "" && base == "" && proto == "" {
			proto = "openai"
			base = "https://api.deepseek.com/v1"
			if model == "" {
				model = "deepseek-chat"
			}
		}
	}

	if base == "" {
		base = "http://127.0.0.1:3425"
	}
	if proto == "" {
		if strings.Contains(base, "127.0.0.1:3425") || strings.Contains(base, "anthropic") {
			proto = "anthropic"
		} else {
			proto = "openai"
		}
	}
	if key == "" {
		key = "magpie"
	}
	if model == "" {
		if proto == "anthropic" {
			model = "deepseek/deepseek-flash"
		} else {
			model = "deepseek-flash"
		}
	}

	return Config{
		Protocol:   proto,
		BaseURL:    strings.TrimRight(base, "/"),
		APIKey:     key,
		Model:      model,
		MergeModel: mergeModel,
		Timeout:    90 * time.Second,
	}
}

// ExtractedItem is a single validated knowledge item produced by the 4-question prompt.
type ExtractedItem struct {
	Mode          string   `json:"mode"`     // "create" | "refine" | "supersede"
	Scope         string   `json:"scope"`    // "project" | "personal"
	Type          string   `json:"type"`     // "decision" | "bugfix" | "correction" | "rule"
	Maturity      string   `json:"maturity"` // "discussed" | "confirmed" | "implemented" | "verified"
	TopicKey      string   `json:"topic_key"`
	TopicKeyCamel string   `json:"topicKey,omitempty"`
	Title         string   `json:"title"`
	Conclusion    string   `json:"conclusion"`
	Reason        string   `json:"reason"`
	Excluded      string   `json:"excluded"`
	Quote         string   `json:"quote"`
	Tags          []string `json:"tags"`
}

// ExtractionResult holds the parsed response from DeepSeek Flash.
type ExtractionResult struct {
	Action       string          `json:"action"` // "skip" | "save"
	Brief        string          `json:"brief"`
	Items        []ExtractedItem `json:"items"`
	DroppedQuote int             `json:"dropped_unverified_quotes"`
}

// Extractor runs the 4-question distillation pipeline with quote verification.
type Extractor struct {
	cfg    Config
	client *http.Client
}

// NewExtractor constructs an Extractor whose HTTP transport bypasses proxy for loopback addresses.
func NewExtractor(cfg Config) *Extractor {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 90 * time.Second
	}
	tr := &http.Transport{
		Proxy: func(req *http.Request) (*url.URL, error) {
			host := req.URL.Hostname()
			if host == "127.0.0.1" || host == "localhost" || host == "::1" {
				return nil, nil
			}
			return http.ProxyFromEnvironment(req)
		},
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}
	return &Extractor{
		cfg: cfg,
		client: &http.Client{
			Transport: tr,
			Timeout:   cfg.Timeout,
		},
	}
}

// ShouldPreSkip drops trivial sessions locally without spending any LLM call.
func ShouldPreSkip(rec *ingest.SessionRecord) bool {
	if rec == nil || len(rec.Turns) == 0 {
		return true
	}
	totalRunes := 0
	for _, t := range rec.Turns {
		totalRunes += len([]rune(strings.TrimSpace(t.UserText))) + len([]rune(strings.TrimSpace(t.FinalAnswer)))
	}
	// Very short one-word pings or empty aborted sessions have no durable knowledge
	return totalRunes < 10
}

// Extract analyzes a redacted SessionRecord against existing active project cards.
func (e *Extractor) Extract(ctx context.Context, project string, rec *ingest.SessionRecord, existingActive []store.Card) (*ExtractionResult, error) {
	if ShouldPreSkip(rec) {
		return &ExtractionResult{Action: "skip"}, nil
	}

	corpus := buildSessionCorpus(rec, 16000)
	corpus, _ = ingest.Redact(corpus)

	prompt := buildExtractionPrompt(project, corpus, existingActive)
	model := e.cfg.Model
	if e.cfg.MergeModel != "" && len(existingActive) > 0 {
		// Use base model by default; MergeModel is available when explicitly configured
		model = e.cfg.Model
	}

	rawResp, err := e.callLLM(ctx, model, systemPrompt, prompt)
	if err != nil {
		return nil, err
	}

	parsed, err := parseExtractionJSON(rawResp)
	if err != nil {
		return nil, fmt.Errorf("parse extraction json: %w (raw=%s)", err, truncateStr(rawResp, 240))
	}

	parsed.Brief, _ = ingest.Redact(strings.TrimSpace(parsed.Brief))
	if strings.EqualFold(parsed.Action, "skip") || len(parsed.Items) == 0 {
		return &ExtractionResult{
			Action: "skip",
			Brief:  parsed.Brief,
		}, nil
	}

	// Verify quotes against actual transcript corpus and redact all fields
	var valid []ExtractedItem
	dropped := 0
	for _, it := range parsed.Items {
		if strings.TrimSpace(it.Title) == "" || strings.TrimSpace(it.Conclusion) == "" {
			continue
		}
		if !VerifyQuote(corpus, it.Quote) {
			dropped++
			continue
		}
		it.Title, _ = ingest.Redact(strings.TrimSpace(it.Title))
		rawTopic := strings.TrimSpace(it.TopicKey)
		if rawTopic == "" {
			rawTopic = strings.TrimSpace(it.TopicKeyCamel)
		}
		rawTopic, _ = ingest.Redact(rawTopic)
		normTopic := store.NormalizeTopicKey(rawTopic)
		if normTopic == "" || normTopic == "general" {
			normTopic = store.NormalizeTopicKey(string(store.NormalizeCardType(it.Type)) + "/" + it.Title)
		}
		it.TopicKey = normTopic
		it.TopicKeyCamel = ""
		it.Conclusion, _ = ingest.Redact(strings.TrimSpace(it.Conclusion))
		it.Reason, _ = ingest.Redact(strings.TrimSpace(it.Reason))
		it.Excluded, _ = ingest.Redact(strings.TrimSpace(it.Excluded))
		it.Quote, _ = ingest.Redact(strings.TrimSpace(it.Quote))
		for i := range it.Tags {
			it.Tags[i], _ = ingest.Redact(strings.TrimSpace(it.Tags[i]))
		}
		valid = append(valid, it)
	}

	if len(valid) == 0 {
		return &ExtractionResult{
			Action:       "skip",
			Brief:        parsed.Brief,
			DroppedQuote: dropped,
		}, nil
	}
	return &ExtractionResult{
		Action:       "save",
		Brief:        parsed.Brief,
		Items:        valid,
		DroppedQuote: dropped,
	}, nil
}

// VerifyQuote checks that `quote` contains meaningful lexical text (at least 4 letter/Han runes,
// preventing pure numeric/timestamp spoofing like "123456" matching "12:34:56") and appears
// verbatim inside `corpus` while preserving ASCII/digit token boundaries.
func VerifyQuote(corpus, quote string) bool {
	normQuote, letterOrHan, hanCount, total := normalizeForQuote(quote)
	if letterOrHan < 4 {
		return false
	}
	if hanCount < 4 && total < 6 {
		return false
	}
	normCorpus, _, _, _ := normalizeForQuote(corpus)
	return strings.Contains(normCorpus, normQuote)
}

func normalizeForQuote(s string) (norm string, letterOrHan int, hanCount int, total int) {
	var b strings.Builder
	prevASCIIAlnum := false
	needSep := false
	for _, r := range strings.ToLower(s) {
		if unicode.Is(unicode.Han, r) {
			b.WriteRune(r)
			hanCount++
			letterOrHan++
			total++
			prevASCIIAlnum = false
			needSep = false
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if prevASCIIAlnum && needSep {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
			if unicode.IsLetter(r) {
				letterOrHan++
			}
			total++
			prevASCIIAlnum = true
			needSep = false
			continue
		}
		// Any punctuation/whitespace between ASCII/digit runs records a boundary
		// so "12:34:56" normalizes to "12 34 56", never "123456".
		if prevASCIIAlnum {
			needSep = true
		}
	}
	return b.String(), letterOrHan, hanCount, total
}

const systemPrompt = `你是一个极度克制的软件工程与个人协作偏好长期知识提炼器。
你的任务是从一段已脱敏的会话中，只判断是否存在以下【四类长期高价值知识】：
1. decision（重要架构/产品/业务决定及原因，尤其是被否决的方案；以及用户明确拍板的个人阶段主线/重要截止节点）
2. bugfix（真实踩坑的故障根因与已确认解法）
3. correction（用户对 AI 错误认知、业务术语、个人工作/沟通习惯、精力节律、设备/工具偏好的明确纠正）
4. rule（后续必须继续遵守的硬性业务/工程约束，或跨项目通用的个人协作与反迎合规范）

严格纪律（违反即失败）：
- 宁缺毋滥（Skip First）：常规改样式、普通读代码查状态、跑构建、一次性小操作、无定论闲聊、未经明说的性格猜测，一律返回 {"action":"skip","brief":"...","items":[]}！绝不硬凑卡片！
- 状态诚实（maturity 只能取四个值之一）：
  * discussed：仅在讨论方案/设想，尚未最终拍板实施
  * confirmed：用户明确拍板确认采用该决定/规则/个人偏好，但尚未改代码或验证
  * implemented：代码或文档已落地修改，但未见完整实测通过证据
  * verified：原文有明确的测试通过或线上实测验证结果（原文只说编译通过绝不能标 verified！）
- 原文引文强校验（quote）：每条知识必须从输入会话中【逐字原样复制】一句关键原话（6~60字，不得改写或总结），程序会校验该子串确实存在于输入中，不存在将被直接丢弃。
- topic_key 演进规则：对照下方给出的【当前项目已有活跃知识卡】和【已有全局个人画像/习惯卡】：
  * 若是全新议题：mode="create"，起一个清晰的英文短路径如 "payment/stored-card-rule"（个人画像类用 "profile/..." 前缀）
  * 若是对已有 topic_key 同一方向补充新细节/新验证：复用该 topic_key，设 mode="refine"
  * 若推翻、废止、修改了已有 topic_key 的核心结论/阈值/技术选型，或个人阶段目标/偏好发生明确切换：复用该 topic_key，设 mode="supersede"（系统会自动把旧卡原件归档保留）
- scope 规则：
  * 默认填 "project"；
  * 仅当用户**明确表达或更新**了跨所有项目通用的个人工作/沟通习惯、精力节律、设备/工具偏好、全局协作约束，或明确带时间节点/阶段切换的个人学习与成长主线时，填 "personal"，并优先对照【已有全局个人画像/习惯卡】复用 profile/* 等既有 topic_key 做 refine 或 supersede；
  * 严禁把单一代码仓内部的局部实现、单次 bug 修复细节写入 personal；严禁基于闲聊或一次性情绪脑补用户隐性性格标签。
- 只输出一个合法 JSON 对象，禁止输出 Markdown 代码块包裹或任何额外解释文字。`

func buildExtractionPrompt(project, corpus string, existing []store.Card) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("当前项目标识：%s\n\n", project))

	isPersonalProj := strings.EqualFold(strings.TrimSpace(project), "personal")
	var projectCards, personalCards []store.Card
	for _, c := range existing {
		if !isPersonalProj && strings.EqualFold(strings.TrimSpace(c.Project), "personal") {
			personalCards = append(personalCards, c)
		} else {
			projectCards = append(projectCards, c)
		}
	}
	if isPersonalProj {
		projectCards = prioritizeProfileCards(projectCards)
	} else {
		personalCards = prioritizeProfileCards(personalCards)
	}

	b.WriteString("【当前项目已有活跃知识卡】（用于复用 topic_key 判断 refine 或 supersede）：\n")
	writePromptCardList(&b, projectCards, 30)

	if !isPersonalProj && len(personalCards) > 0 {
		b.WriteString("【已有全局个人画像/习惯卡】（仅在用户明确更新跨项目个人偏好/精力/阶段主线时复用 topic_key 做 refine 或 supersede）：\n")
		writePromptCardList(&b, personalCards, 15)
	}

	b.WriteString("【待提炼会话内容】：\n")
	b.WriteString(corpus)
	b.WriteString(`

请严格按以下 JSON 结构返回（不要用 markdown 代码块）：
{"action":"skip 或 save","brief":"35字内一句话概括本次会话做了什么","items":[{"mode":"create|refine|supersede","scope":"project|personal","type":"decision|bugfix|correction|rule","maturity":"discussed|confirmed|implemented|verified","topic_key":"module/topic-slug","title":"25字内中文标题","conclusion":"核心结论或规则","reason":"原因或故障根因","excluded":"已排除方案或踩坑点（无则空字符串）","quote":"从上面会话逐字复制的一句关键原话（至少6个汉字或字母）","tags":["标签1","标签2"]}]}`)
	return b.String()
}

func prioritizeProfileCards(cards []store.Card) []store.Card {
	if len(cards) <= 1 {
		return cards
	}
	out := make([]store.Card, 0, len(cards))
	for _, c := range cards {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.TopicKey)), "profile/") {
			out = append(out, c)
		}
	}
	for _, c := range cards {
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.TopicKey)), "profile/") {
			out = append(out, c)
		}
	}
	return out
}

func writePromptCardList(b *strings.Builder, cards []store.Card, limit int) {
	if len(cards) == 0 {
		b.WriteString("（暂无）\n\n")
		return
	}
	if len(cards) > limit {
		cards = cards[:limit]
	}
	for _, c := range cards {
		topicKey, _ := ingest.Redact(c.TopicKey)
		title, _ := ingest.Redact(c.Title)
		summary, _ := ingest.Redact(c.SummaryLine())
		b.WriteString(fmt.Sprintf("- topic_key=%s | type=%s | title=%s | 结论=%s\n",
			topicKey, c.Type, title, summary))
	}
	b.WriteString("\n")
}

func buildSessionCorpus(rec *ingest.SessionRecord, budgetRunes int) string {
	var parts []string
	for idx, t := range rec.Turns {
		var tb strings.Builder
		tb.WriteString(fmt.Sprintf("--- 第 %d 轮 ---\n", idx+1))
		if u := strings.TrimSpace(t.UserText); u != "" {
			tb.WriteString("[用户]: " + truncateRunesClean(u, 1500) + "\n")
		}
		if a := strings.TrimSpace(t.FinalAnswer); a != "" {
			tb.WriteString("[助手结论]: " + truncateRunesClean(a, 2200) + "\n")
		}
		if len(t.TouchedFiles) > 0 {
			files := t.TouchedFiles
			if len(files) > 10 {
				files = files[:10]
			}
			tb.WriteString("[涉及文件]: " + strings.Join(files, ", ") + "\n")
		}
		parts = append(parts, tb.String())
	}
	full := strings.Join(parts, "\n")
	runes := []rune(full)
	if len(runes) <= budgetRunes {
		return full
	}
	// Preserve first 35% (initial goal/constraints) and last 65% (final decisions/resolutions)
	head := budgetRunes * 35 / 100
	tail := budgetRunes - head
	return string(runes[:head]) + "\n\n...[中间过程已省略]...\n\n" + string(runes[len(runes)-tail:])
}

func truncateRunesClean(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	// Keep head + tail so quotes at either end of a long response remain intact
	head := max * 60 / 100
	tail := max - head
	return string(r[:head]) + " … " + string(r[len(r)-tail:])
}

func (e *Extractor) callLLM(ctx context.Context, model, sysPrompt, userPrompt string) (string, error) {
	if e.cfg.Protocol == "anthropic" {
		return e.callAnthropic(ctx, model, sysPrompt, userPrompt)
	}
	return e.callOpenAI(ctx, model, sysPrompt, userPrompt)
}

func (e *Extractor) callAnthropic(ctx context.Context, model, sysPrompt, userPrompt string) (string, error) {
	endpoint := e.cfg.BaseURL
	if !strings.HasSuffix(endpoint, "/v1/messages") {
		endpoint = strings.TrimRight(endpoint, "/") + "/v1/messages"
	}
	payload := map[string]any{
		"model":       model,
		"max_tokens":  4096,
		"temperature": 0.1,
		"system":      sysPrompt,
		"messages": []map[string]string{
			{"role": "user", "content": userPrompt},
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("x-api-key", e.cfg.APIKey)
	req.Header.Set("Authorization", "Bearer "+e.cfg.APIKey)

	resp, err := e.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("anthropic request failed: %w", err)
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("anthropic status %d: %s", resp.StatusCode, truncateStr(string(respBytes), 300))
	}

	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return "", err
	}
	var out strings.Builder
	for _, block := range parsed.Content {
		if block.Type == "text" || block.Type == "" {
			out.WriteString(block.Text)
		}
	}
	if strings.TrimSpace(out.String()) == "" {
		return "", errors.New("empty anthropic response text")
	}
	return out.String(), nil
}

func (e *Extractor) callOpenAI(ctx context.Context, model, sysPrompt, userPrompt string) (string, error) {
	endpoint := e.cfg.BaseURL
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		endpoint = strings.TrimRight(endpoint, "/") + "/chat/completions"
	}
	payload := map[string]any{
		"model":       model,
		"max_tokens":  4096,
		"temperature": 0.1,
		"messages": []map[string]string{
			{"role": "system", "content": sysPrompt},
			{"role": "user", "content": userPrompt},
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.cfg.APIKey)
	}

	resp, err := e.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("openai request failed: %w", err)
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("openai status %d: %s", resp.StatusCode, truncateStr(string(respBytes), 300))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 || strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
		return "", errors.New("empty openai choices")
	}
	return parsed.Choices[0].Message.Content, nil
}

func parseExtractionJSON(raw string) (*ExtractionResult, error) {
	s := strings.TrimSpace(raw)
	// Strip optional ```json ... ``` fences if model emitted them despite instructions
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if endFence := strings.LastIndex(s, "```"); endFence >= 0 {
			s = s[:endFence]
		}
		s = strings.TrimSpace(s)
	}
	// Locate outermost JSON object
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		s = s[start : end+1]
	}
	var res ExtractionResult
	if err := json.Unmarshal([]byte(s), &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func truncateStr(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
