package extract

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"qmemory/internal/config"
	"qmemory/internal/ingest"
	"qmemory/internal/store"
)

// Config controls the LLM extraction backend (supports Anthropic Messages API & OpenAI Chat Completions).
type Config struct {
	Protocol     string // "anthropic" or "openai"
	BaseURL      string
	APIKey       string
	Model        string
	MergeModel   string
	Timeout      time.Duration
	RetryBackoff time.Duration
}

// ErrLLMNotConfigured is returned before making a request without a usable endpoint or key.
var ErrLLMNotConfigured = errors.New("LLM 未配置，请设置 DEEPSEEK_API_KEY、OPENAI_API_KEY、ANTHROPIC_API_KEY 之一，或配置 ~/.local/share/qmemory/config.json")

// ConfigFromEnv prefers explicit environment settings, then local settings,
// then the first available provider's defaults.
func ConfigFromEnv() Config {
	file := config.Load()
	setting := func(name, fallback string) string {
		return cmp.Or(strings.TrimSpace(os.Getenv(name)), strings.TrimSpace(fallback))
	}
	cfg := Config{
		Protocol:   strings.ToLower(setting("QMEMORY_LLM_PROTOCOL", file.LLMProtocol)),
		BaseURL:    strings.TrimRight(setting("QMEMORY_LLM_BASE_URL", file.LLMBaseURL), "/"),
		APIKey:     setting("QMEMORY_LLM_API_KEY", file.LLMAPIKey),
		Model:      setting("QMEMORY_LLM_MODEL", file.LLMModel),
		MergeModel: setting("QMEMORY_MERGE_MODEL", file.MergeModel),
		Timeout:    90 * time.Second,
	}
	for _, provider := range []struct{ env, protocol, base, model string }{
		{"DEEPSEEK_API_KEY", "openai", "https://api.deepseek.com/v1", "deepseek-chat"},
		{"OPENAI_API_KEY", "openai", "https://api.openai.com/v1", "gpt-4o-mini"},
		{"ANTHROPIC_API_KEY", "anthropic", "https://api.anthropic.com", "claude-haiku-4-5"},
	} {
		// Never forward a provider key to a custom endpoint.
		key := strings.TrimSpace(os.Getenv(provider.env))
		if (cfg.BaseURL == "" && key == "") || (cfg.BaseURL != "" && cfg.BaseURL != provider.base) {
			continue
		}
		cfg.BaseURL = provider.base
		cfg.APIKey = cmp.Or(cfg.APIKey, key)
		cfg.Protocol = cmp.Or(cfg.Protocol, provider.protocol)
		cfg.Model = cmp.Or(cfg.Model, provider.model)
		break
	}
	if cfg.Protocol == "" {
		cfg.Protocol = "openai"
		if strings.Contains(strings.ToLower(cfg.BaseURL), "anthropic") {
			cfg.Protocol = "anthropic"
		}
	}
	return cfg
}

func isLoopback(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}

// ExtractedItem is a single validated knowledge item produced by the 4-question prompt.
type ExtractedItem struct {
	Mode          string   `json:"mode"` // "create" | "refine" | "supersede"
	SupersedesID  string   `json:"supersedes_id,omitempty"`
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

// ExtractionResult holds validated items and the model that produced the final response.
type ExtractionResult struct {
	ModelUsed    string          `json:"model_used,omitempty"`
	Action       string          `json:"action"` // "skip" | "save"
	Brief        string          `json:"brief"`
	Items        []ExtractedItem `json:"items"`
	DroppedNoise int             `json:"dropped_noise,omitempty"`
	DroppedQuote int             `json:"dropped_unverified_quotes"`
}

func (r *ExtractionResult) proposesSupersede() bool {
	return r.Action == "save" && slices.ContainsFunc(r.Items, func(it ExtractedItem) bool {
		return strings.EqualFold(strings.TrimSpace(it.Mode), "supersede")
	})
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
			if isLoopback(host) {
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ShouldPreSkip(rec) {
		return &ExtractionResult{Action: "skip"}, nil
	}

	corpus := buildSessionCorpus(rec, 16000)
	corpus, _ = ingest.Redact(corpus)

	prompt := buildExtractionPrompt(project, corpus, existingActive)
	model := e.cfg.Model
	merge := e.cfg.MergeModel
	// Parse recovery and independent supersede review share one extra pass.
	var parsed *ExtractionResult
	for attempt := 0; ; attempt++ {
		raw, err := e.callLLM(ctx, model, systemPrompt, prompt)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		parsed, err = parseExtractionJSON(raw)
		if err == nil {
			if attempt == 0 && merge != "" && merge != model && parsed.proposesSupersede() {
				model = merge
				prompt += "\n请独立复核会话是否明确推翻已有核心结论，仅在原文依据充分时使用 supersede，返回完整提炼结果。"
				continue
			}
			break
		}
		if attempt == 1 {
			return nil, fmt.Errorf("parse extraction json: %w", err)
		}
		if merge != "" {
			model = merge
		}
		if err := e.waitRetry(ctx); err != nil {
			return nil, err
		}
	}

	brief, _ := ingest.Redact(strings.TrimSpace(parsed.Brief))
	result := &ExtractionResult{Action: "skip", ModelUsed: model, Brief: brief}
	if parsed.Action == "skip" {
		return result, nil
	}

	// Verify quotes against actual transcript corpus and redact all fields
	for _, it := range parsed.Items {
		if strings.TrimSpace(it.Title) == "" || strings.TrimSpace(it.Conclusion) == "" {
			continue
		}
		if !VerifyQuote(corpus, it.Quote) {
			result.DroppedQuote++
			continue
		}
		it.Title, _ = ingest.Redact(strings.TrimSpace(it.Title))
		it.Excluded, _ = ingest.Redact(strings.TrimSpace(it.Excluded))
		if store.IsProgressNoiseTitle(store.NormalizeCardType(it.Type), it.Title, it.Excluded) {
			result.DroppedNoise++
			continue
		}
		it.SupersedesID, _ = ingest.Redact(strings.TrimSpace(it.SupersedesID))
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
		it.Quote, _ = ingest.Redact(strings.TrimSpace(it.Quote))
		var cleanTags []string
		for _, tag := range it.Tags {
			tag, _ = ingest.Redact(strings.TrimSpace(tag))
			if tag == "" || store.HasPinnedTag([]string{tag}) {
				continue
			}
			cleanTags = append(cleanTags, tag)
		}
		it.Tags = cleanTags
		result.Items = append(result.Items, it)
	}

	if len(result.Items) > 0 {
		result.Action = "save"
	}
	return result, nil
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

const systemPrompt = `你是一个极度克制的软件工程长期知识提炼器。
你的任务是从一段已脱敏的开发会话中，只判断是否存在以下【四类长期高价值知识】：
1. decision（重要架构/产品/业务决定及原因，尤其是被否决的方案）
2. bugfix（真实踩坑的故障根因与已确认解法）
3. correction（用户对 AI 错误认知、业务术语或工作偏好的明确纠正）
4. rule（后续开发必须继续遵守的硬性业务或工程约束）

严格纪律（违反即失败）：
- 宁缺毋滥（Skip First）：常规改样式、普通读代码查状态、跑构建、一次性小操作、无定论闲聊，一律返回 {"action":"skip","brief":"...","items":[]}！绝不硬凑卡片！
- 禁止提炼“某功能或模块已落地、已完成、已补齐、已实测通过、已真机验证、已通过回归、排期顺延”等工作进度流水账，进度只写入 brief；只沉淀下次换会话或换项目仍会复用的经验教训、避坑根因与硬规范。
- 禁止提炼“本次重构只用某模型”等临时单次调度指令，不得将其当成长期偏好或规则。
- 克制粒度（防细碎卡膨胀）：
  * bugfix 仅沉淀跨会话仍可能复发、或揭示模块隐性契约/通用根因的问题；单次临时调试、微调拼写或同类局部修补不要另建新卡，优先对已有同模块 topic_key 做 mode="refine" 合并；
  * 单次会话最多输出 3 条最高价值卡片，聚焦最核心的决定、红线或根因。
- 状态诚实（maturity 只能取四个值之一）：
  * discussed：仅在讨论方案/设想，尚未最终拍板实施
  * confirmed：用户明确拍板确认采用该决定/规则，但尚未改代码
  * implemented：代码或文档已落地修改，但未见完整实测通过证据
  * verified：原文有明确的测试通过或线上实测验证结果（原文只说编译通过绝不能标 verified！）
- 原文引文强校验（quote）：每条知识必须从输入会话中【逐字原样复制】一句关键原话（6~60字，不得改写或总结），程序会校验该子串确实存在于输入中，不存在将被直接丢弃。
- topic_key 演进规则：对照下方给出的【当前项目已有活跃知识卡】：
  * 若是全新议题：mode="create"，起一个清晰的英文短路径如 "payment/stored-card-rule"
  * 若是对已有 topic_key 同一方向补充新细节/新验证：复用该 topic_key，设 mode="refine"
  * 若新规则明确推翻或废止已有卡的核心结论、阈值或技术选型，即使 topic_key 不同，也设 mode="supersede"，将旧卡方括号内的 ID 原样填入 supersedes_id（不含方括号）。同一议题优先复用原 topic_key，禁止编造 ID，其他模式省略 supersedes_id。
  * 严禁自动创建、修改或替代任何 profile/* 个人画像卡（profile/* 仅允许用户显式调用 memory_record 手动维护）
- scope 默认填 "project"；仅当用户表达了跨所有项目通用的工程协作规范时填 "personal"。若当前项目标识为 "personal"，严禁把单一代码仓内部的局部实现或单次 bug 修复细节写入 personal，只沉淀跨项目长期通用的工程规则。
- 只输出一个合法 JSON 对象，禁止输出 Markdown 代码块包裹或任何额外解释文字。`

func buildExtractionPrompt(project, corpus string, existing []store.Card) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("当前项目标识：%s\n\n", project))

	var visible []store.Card
	for _, c := range existing {
		normKey := store.NormalizeTopicKey(c.TopicKey)
		if normKey == "profile" || strings.HasPrefix(normKey, "profile/") {
			continue
		}
		visible = append(visible, c)
	}

	b.WriteString("【当前项目已有活跃知识卡】（用于复用 topic_key 判断 refine 或 supersede）：\n")
	writePromptCardList(&b, visible, 30)

	b.WriteString("【待提炼会话内容】：\n")
	b.WriteString(corpus)
	b.WriteString(`

请严格按以下 JSON 结构返回（不要用 markdown 代码块）：
{"action":"skip 或 save","brief":"35字内一句话概括本次会话做了什么","items":[{"mode":"create|refine|supersede","supersedes_id":"仅 supersede 时填写旧卡 ID","scope":"project|personal","type":"decision|bugfix|correction|rule","maturity":"discussed|confirmed|implemented|verified","topic_key":"module/topic-slug","title":"25字内中文标题","conclusion":"核心结论或规则","reason":"原因或故障根因","excluded":"已排除方案或踩坑点（无则空字符串）","quote":"从上面会话逐字复制的一句关键原话（至少6个汉字或字母）","tags":["标签1","标签2"]}]}`)
	return b.String()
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
		id, _ := ingest.Redact(c.ID)
		topicKey, _ := ingest.Redact(c.TopicKey)
		title, _ := ingest.Redact(c.Title)
		summary, _ := ingest.Redact(c.SummaryLine())
		b.WriteString(fmt.Sprintf("- [%s] topic_key=%s | type=%s | title=%s | 结论=%s\n",
			id, topicKey, c.Type, title, summary))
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

type httpStatusError struct {
	protocol string
	status   int
	detail   string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("%s status %d: %s", e.protocol, e.status, e.detail)
}

func retryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var status *httpStatusError
	if errors.As(err, &status) {
		return status.status == http.StatusTooManyRequests || (status.status >= 500 && status.status < 600)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) {
		return true
	}
	// http.Client wraps even permanent errors in *url.Error, itself a net.Error.
	var netErr net.Error
	return errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary())
}

func (e *Extractor) waitRetry(ctx context.Context) error {
	backoff := e.cfg.RetryBackoff
	if backoff <= 0 {
		backoff = 2 * time.Second
	}
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (e *Extractor) callLLM(ctx context.Context, model, sysPrompt, userPrompt string) (string, error) {
	u, err := url.Parse(e.cfg.BaseURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		(!isLoopback(u.Hostname()) && strings.TrimSpace(e.cfg.APIKey) == "") {
		return "", ErrLLMNotConfigured
	}
	do := e.callOpenAI
	if e.cfg.Protocol == "anthropic" {
		do = e.callAnthropic
	}
	sysPrompt, _ = ingest.Redact(sysPrompt)
	userPrompt, _ = ingest.Redact(userPrompt)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		res, err := do(ctx, model, sysPrompt, userPrompt)
		if attempt == 2 || !retryable(err) {
			return res, err
		}
		if err := e.waitRetry(ctx); err != nil {
			return "", err
		}
	}
}

func readLLMResponse(resp *http.Response, protocol string) ([]byte, error) {
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 300 {
		detail, _ := ingest.Redact(string(data))
		return nil, &httpStatusError{protocol, resp.StatusCode, truncateStr(detail, 300)}
	}
	return data, err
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
	if e.cfg.APIKey != "" {
		req.Header.Set("x-api-key", e.cfg.APIKey)
		req.Header.Set("Authorization", "Bearer "+e.cfg.APIKey)
	}

	resp, err := e.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("anthropic request failed: %w", err)
	}
	respBytes, err := readLLMResponse(resp, "anthropic")
	if err != nil {
		return "", err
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
	respBytes, err := readLLMResponse(resp, "openai")
	if err != nil {
		return "", err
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
	// Ignore prose and Markdown fences outside balanced objects. Only repair
	// unescaped control bytes in strings and trailing commas after values.
	var obj []byte
	var quoted, escaped bool
	depth := 0
	lastErr := errors.New("no complete extraction object")
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if depth == 0 && c != '{' {
			continue
		}
		if quoted {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				quoted = false
			case c < 0x20:
				obj = fmt.Appendf(obj, "\\u%04x", c)
				continue
			}
		} else {
			if c < 0x20 {
				// Use whitespace so separate tokens cannot be joined by a repair.
				c = ' '
			}
			switch c {
			case '"':
				quoted = true
			case '{':
				depth++
			case '}', ']':
				if c == '}' {
					depth--
				}
				trimmed := bytes.TrimRight(obj, " \r\n\t")
				if len(trimmed) > 0 && trimmed[len(trimmed)-1] == ',' {
					prev := bytes.TrimRight(trimmed[:len(trimmed)-1], " \r\n\t")
					if len(prev) > 0 && strings.IndexByte("[{,", prev[len(prev)-1]) < 0 {
						obj = prev
					}
				}
			}
		}
		obj = append(obj, c)
		if depth != 0 {
			continue
		}
		var res ExtractionResult
		if err := json.Unmarshal(obj, &res); err != nil {
			lastErr = err
		} else {
			res.Action = strings.ToLower(strings.TrimSpace(res.Action))
			if res.Action == "skip" || res.Action == "save" {
				return &res, nil
			}
			lastErr = errors.New("expected extraction action skip or save")
		}
		obj = obj[:0]
	}
	return nil, lastErr
}

func truncateStr(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
