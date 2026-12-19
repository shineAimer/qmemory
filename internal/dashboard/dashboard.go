// Package dashboard renders a self-contained offline HTML knowledge dashboard
// from QMemory's SQLite card snapshot, GC plan, and telemetry summary.
package dashboard

import (
	"bytes"
	"encoding/json"
	"html/template"
	"io"
	"sort"
	"strings"
	"time"

	"qmemory/internal/ingest"
	"qmemory/internal/store"
	"qmemory/internal/telemetry"
)

// Input bundles read-only data needed to render an offline or interactive HTML dashboard.
type Input struct {
	GeneratedAt time.Time
	VaultRoot   string
	Days        int
	StaleDays   int
	Cards       []store.Card
	Telemetry   telemetry.Summary
	Health      *store.HealthReport
	Interactive bool
	CSRFToken   string
}

type cardDTO struct {
	ID           string `json:"id"`
	Project      string `json:"project"`
	TopicKey     string `json:"topic_key"`
	Type         string `json:"type"`
	Status       string `json:"status"`
	Maturity     string `json:"maturity"`
	Title        string `json:"title"`
	Summary      string `json:"summary"`
	UpdatedAt    string `json:"updated_at"`
	Supersedes   string `json:"supersedes,omitempty"`
	SupersededBy string `json:"superseded_by,omitempty"`
	Stale        bool   `json:"stale,omitempty"`
}

type projectDTO struct {
	Project    string `json:"project"`
	Active     int    `json:"active"`
	Superseded int    `json:"superseded"`
}

type chainNodeDTO struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	Maturity  string `json:"maturity"`
	UpdatedAt string `json:"updated_at"`
}

type chainDTO struct {
	Project  string         `json:"project"`
	TopicKey string         `json:"topic_key"`
	Nodes    []chainNodeDTO `json:"nodes"`
}

type payloadDTO struct {
	GeneratedAt string              `json:"generated_at"`
	Days        int                 `json:"days"`
	StaleDays   int                 `json:"stale_days"`
	Interactive bool                `json:"interactive,omitempty"`
	CSRFToken   string              `json:"csrf_token,omitempty"`
	TotalActive int                 `json:"total_active"`
	TotalArch   int                 `json:"total_archived"`
	Sessions    int                 `json:"sessions"`
	FailedHooks int                 `json:"failed_hooks"`
	MCP         telemetry.MCPStats  `json:"mcp"`
	Hook        telemetry.HookStats `json:"hook"`
	TopReads    []telemetry.Count   `json:"top_reads"`
	ZeroHits    []telemetry.Count   `json:"zero_hits"`
	Projects    []projectDTO        `json:"projects"`
	Chains      []chainDTO          `json:"chains"`
	Cards       []cardDTO           `json:"cards"`
}

var pageTmpl = template.Must(template.New("dashboard").Parse(dashboardHTML))

// RenderHTML writes a self-contained, zero-external-dependency HTML dashboard.
func RenderHTML(w io.Writer, in Input) error {
	now := in.GeneratedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	days := in.Days
	if days <= 0 {
		days = 7
	}
	staleDays := in.StaleDays
	if staleDays <= 0 {
		staleDays = 14
	}
	cutoff := now.Add(-time.Duration(staleDays) * 24 * time.Hour)

	byID := make(map[string]cardDTO, len(in.Cards))
	cards := make([]cardDTO, 0, len(in.Cards))
	projCounts := make(map[string]*projectDTO)
	totalActive, totalArch := 0, 0

	for _, c := range in.Cards {
		title, _ := ingest.Redact(c.Title)
		summary, _ := ingest.Redact(c.SummaryLine())
		topic, _ := ingest.Redact(c.TopicKey)
		proj, _ := ingest.Redact(c.Project)
		stale := false
		if c.Status == store.StatusActive && c.Maturity == store.MaturityDiscussed {
			if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(c.UpdatedAt)); err == nil && ts.Before(cutoff) {
				stale = true
			}
		}
		dto := cardDTO{
			ID:           c.ID,
			Project:      proj,
			TopicKey:     topic,
			Type:         string(c.Type),
			Status:       string(c.Status),
			Maturity:     string(c.Maturity),
			Title:        title,
			Summary:      summary,
			UpdatedAt:    c.UpdatedAt,
			Supersedes:   c.Supersedes,
			SupersededBy: c.SupersededBy,
			Stale:        stale,
		}
		cards = append(cards, dto)
		byID[dto.ID] = dto
		pc := projCounts[dto.Project]
		if pc == nil {
			pc = &projectDTO{Project: dto.Project}
			projCounts[dto.Project] = pc
		}
		if c.Status == store.StatusActive {
			pc.Active++
			totalActive++
		} else {
			pc.Superseded++
			totalArch++
		}
	}

	sort.Slice(cards, func(i, j int) bool {
		if cards[i].UpdatedAt != cards[j].UpdatedAt {
			return cards[i].UpdatedAt > cards[j].UpdatedAt
		}
		return cards[i].ID < cards[j].ID
	})

	projects := make([]projectDTO, 0, len(projCounts))
	for _, p := range projCounts {
		projects = append(projects, *p)
	}
	sort.Slice(projects, func(i, j int) bool {
		if projects[i].Active != projects[j].Active {
			return projects[i].Active > projects[j].Active
		}
		return projects[i].Project < projects[j].Project
	})

	chains := buildChains(cards, byID)

	sessions, failedHooks := 0, 0
	if in.Health != nil {
		sessions = in.Health.TotalSessions
		failedHooks = in.Health.FailedHooks
	}

	payload := payloadDTO{
		GeneratedAt: now.Format("2006-01-02 15:04Z"),
		Days:        days,
		StaleDays:   staleDays,
		Interactive: in.Interactive,
		CSRFToken:   in.CSRFToken,
		TotalActive: totalActive,
		TotalArch:   totalArch,
		Sessions:    sessions,
		FailedHooks: failedHooks,
		MCP:         in.Telemetry.MCP,
		Hook:        in.Telemetry.Hook,
		TopReads:    in.Telemetry.TopReadCards,
		ZeroHits:    in.Telemetry.TopZeroHitQueries,
		Projects:    projects,
		Chains:      chains,
		Cards:       cards,
	}

	// json.Marshal escapes <, >, & as \u003c, \u003e, \u0026 so embedding inside <script type="application/json"> is XSS-safe.
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	err = pageTmpl.Execute(&buf, struct {
		GeneratedAt string
		DataJSON    template.JS
	}{
		GeneratedAt: payload.GeneratedAt,
		DataJSON:    template.JS(rawJSON),
	})
	if err != nil {
		return err
	}
	_, err = w.Write(buf.Bytes())
	return err
}

func buildChains(cards []cardDTO, byID map[string]cardDTO) []chainDTO {
	var chains []chainDTO
	for _, c := range cards {
		if c.Supersedes == "" || c.SupersededBy != "" {
			continue
		}
		var rev []chainNodeDTO
		seen := map[string]bool{}
		cur := c
		for len(rev) < 12 {
			if seen[cur.ID] {
				break
			}
			seen[cur.ID] = true
			rev = append(rev, chainNodeDTO{
				ID:        cur.ID,
				Title:     cur.Title,
				Status:    cur.Status,
				Maturity:  cur.Maturity,
				UpdatedAt: cur.UpdatedAt,
			})
			if cur.Supersedes == "" {
				break
			}
			prev, ok := byID[cur.Supersedes]
			if !ok {
				rev = append(rev, chainNodeDTO{
					ID:     cur.Supersedes,
					Title:  "(历史原件缺失)",
					Status: "missing",
				})
				break
			}
			cur = prev
		}
		if len(rev) < 2 {
			continue
		}
		// Reverse to chronological order (oldest -> newest)
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		chains = append(chains, chainDTO{
			Project:  c.Project,
			TopicKey: c.TopicKey,
			Nodes:    rev,
		})
	}
	return chains
}

const dashboardHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>QMemory 知识星图与健康看板</title>
<style>
:root {
  --bg: #0f172a;
  --surface: #1e293b;
  --surface-2: #273449;
  --border: #334155;
  --text: #f1f5f9;
  --muted: #94a3b8;
  --accent: #38bdf8;
  --ok: #34d399;
  --warn: #fbbf24;
  --danger: #f87171;
  --rule: #f472b6;
  --dec: #60a5fa;
  --bug: #fb923c;
  --cor: #a78bfa;
}
* { box-sizing: border-box; }
body {
  margin: 0;
  font-family: system-ui, -apple-system, "PingFang SC", "Microsoft YaHei", "Noto Sans SC", sans-serif;
  background: var(--bg);
  color: var(--text);
  line-height: 1.5;
}
.wrap { max-width: 1280px; margin: 0 auto; padding: 24px 20px 48px; }
header { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: baseline; gap: 12px; margin-bottom: 20px; border-bottom: 1px solid var(--border); padding-bottom: 14px; }
h1 { margin: 0; font-size: 24px; letter-spacing: -0.01em; }
.meta { color: var(--muted); font-size: 13px; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
.kpis { display: grid; grid-template-columns: repeat(auto-fit, minmax(210px, 1fr)); gap: 12px; margin-bottom: 20px; }
.kpi { background: var(--surface); border: 1px solid var(--border); border-radius: 12px; padding: 14px 16px; }
.kpi .label { font-size: 12px; color: var(--muted); text-transform: uppercase; letter-spacing: 0.04em; }
.kpi .val { font-size: 26px; font-weight: 700; margin-top: 4px; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
.kpi .sub { font-size: 12px; color: var(--muted); margin-top: 4px; }
.grid-2 { display: grid; grid-template-columns: 1.2fr 1fr; gap: 16px; margin-bottom: 20px; }
@media (max-width: 900px) { .grid-2 { grid-template-columns: 1fr; } }
.panel { background: var(--surface); border: 1px solid var(--border); border-radius: 12px; padding: 16px; }
.panel h2 { margin: 0 0 12px; font-size: 16px; display: flex; justify-content: space-between; align-items: center; }
.bar-row { display: grid; grid-template-columns: 150px 1fr 56px; align-items: center; gap: 10px; margin: 8px 0; cursor: pointer; }
.bar-row:hover .bar-name { color: var(--accent); }
.bar-name { font-size: 13px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.bar-track { height: 10px; background: var(--bg); border-radius: 99px; overflow: hidden; }
.bar-fill { height: 100%; background: linear-gradient(90deg, #38bdf8, #818cf8); border-radius: 99px; }
.bar-num { text-align: right; font-size: 12px; color: var(--muted); font-family: ui-monospace, monospace; }
.chain { border: 1px solid var(--border); background: var(--bg); border-radius: 10px; padding: 10px 12px; margin-bottom: 10px; }
.chain-head { font-size: 12px; color: var(--accent); margin-bottom: 6px; font-family: ui-monospace, monospace; }
.chain-nodes { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
.chain-node { background: var(--surface); border: 1px solid var(--border); border-radius: 8px; padding: 6px 10px; font-size: 12px; }
.chain-node.active { border-color: var(--ok); }
.chain-arrow { color: var(--muted); font-weight: 700; }
.toolbar { display: flex; flex-wrap: wrap; gap: 10px; margin-bottom: 14px; align-items: center; }
input[type="search"], select {
  background: var(--bg); color: var(--text); border: 1px solid var(--border);
  border-radius: 8px; padding: 8px 12px; font-size: 14px; outline: none;
}
input[type="search"] { flex: 1; min-width: 220px; }
input[type="search"]:focus, select:focus { border-color: var(--accent); }
.pill { display: inline-block; padding: 2px 8px; border-radius: 99px; font-size: 11px; font-weight: 600; }
.t-rule { background: rgba(244,114,182,0.16); color: var(--rule); }
.t-decision { background: rgba(96,165,250,0.16); color: var(--dec); }
.t-bugfix { background: rgba(251,146,60,0.16); color: var(--bug); }
.t-correction { background: rgba(167,139,250,0.16); color: var(--cor); }
.m-stale { background: rgba(251,191,36,0.18); color: var(--warn); }
.cards { display: grid; grid-template-columns: repeat(auto-fill, minmax(340px, 1fr)); gap: 12px; }
.card { background: var(--bg); border: 1px solid var(--border); border-radius: 10px; padding: 12px 14px; display: flex; flex-direction: column; gap: 6px; }
.card.stale { border-color: rgba(251,191,36,0.55); }
.card-top { display: flex; justify-content: space-between; gap: 8px; align-items: center; flex-wrap: wrap; }
.card-id { font-family: ui-monospace, monospace; font-size: 11px; color: var(--muted); }
.card-title { font-weight: 600; font-size: 15px; }
.card-sum { font-size: 13px; color: #cbd5e1; }
.card-foot { display: flex; justify-content: space-between; font-size: 11px; color: var(--muted); font-family: ui-monospace, monospace; margin-top: auto; padding-top: 6px; border-top: 1px dashed var(--border); }
.cmd { margin-top: 6px; font-size: 11px; font-family: ui-monospace, monospace; background: var(--surface-2); padding: 5px 8px; border-radius: 6px; color: var(--warn); overflow-x: auto; white-space: nowrap; }
.empty { color: var(--muted); font-size: 13px; padding: 12px 0; }
.actions { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 6px; }
button.btn { background: var(--surface-2); color: var(--text); border: 1px solid var(--border); border-radius: 7px; padding: 5px 10px; font-size: 12px; cursor: pointer; }
button.btn:hover { border-color: var(--accent); color: var(--accent); }
button.btn.ok { border-color: rgba(52,211,153,0.45); color: var(--ok); }
button.btn.warn { border-color: rgba(251,191,36,0.45); color: var(--warn); }
.head-actions { display: flex; gap: 8px; align-items: center; }
.drawer-mask { position: fixed; inset: 0; background: rgba(2,6,23,0.68); display: none; justify-content: flex-end; z-index: 50; }
.drawer-mask.open { display: flex; }
.drawer { width: min(680px, 94vw); height: 100%; background: var(--surface); border-left: 1px solid var(--border); padding: 20px; overflow-y: auto; display: flex; flex-direction: column; gap: 12px; }
.drawer-head { display: flex; justify-content: space-between; align-items: center; gap: 10px; border-bottom: 1px solid var(--border); padding-bottom: 10px; }
.drawer pre { background: var(--bg); border: 1px solid var(--border); border-radius: 10px; padding: 14px; font-size: 13px; white-space: pre-wrap; word-break: break-word; overflow-x: auto; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; margin: 0; }
.toast { position: fixed; right: 20px; bottom: 20px; background: var(--surface-2); border: 1px solid var(--accent); color: var(--text); padding: 10px 14px; border-radius: 10px; font-size: 13px; display: none; z-index: 60; }
.toast.show { display: block; }
</style>
</head>
<body>
<div class="wrap">
  <header>
    <div>
      <h1>QMemory 知识星图与健康看板</h1>
      <div class="meta" id="mode-meta">离线快照生成于 {{.GeneratedAt}} · 本地只读零外链</div>
    </div>
    <div class="head-actions" id="head-actions"></div>
  </header>
  <section class="kpis" id="kpis"></section>
  <section class="grid-2">
    <div class="panel">
      <h2>项目知识分布 <span class="meta">点击过滤</span></h2>
      <div id="projects"></div>
    </div>
    <div class="panel">
      <h2>决策与规则演进链 <span class="meta" id="chain-count"></span></h2>
      <div id="chains"></div>
    </div>
  </section>
  <section class="panel">
    <h2>知识卡浏览器 <span class="meta" id="shown-count"></span></h2>
    <div class="toolbar">
      <input id="q" type="search" placeholder="搜索标题、结论、主题键、卡片 ID…">
      <select id="f-proj"><option value="">全部项目</option></select>
      <select id="f-type">
        <option value="">全部类型</option>
        <option value="rule">rule</option>
        <option value="correction">correction</option>
        <option value="decision">decision</option>
        <option value="bugfix">bugfix</option>
      </select>
      <select id="f-status">
        <option value="active">仅活跃卡</option>
        <option value="stale">仅超期草稿</option>
        <option value="superseded">仅历史归档</option>
        <option value="">全部状态</option>
      </select>
    </div>
    <div class="cards" id="cards"></div>
  </section>
</div>
<div class="drawer-mask" id="drawer-mask">
  <aside class="drawer">
    <div class="drawer-head">
      <strong id="drawer-title">卡片详情</strong>
      <button class="btn" id="drawer-close">关闭</button>
    </div>
    <div class="actions" id="drawer-actions"></div>
    <pre id="drawer-body"></pre>
    <div id="drawer-history"></div>
  </aside>
</div>
<div class="toast" id="toast"></div>
<script id="qmemory-data" type="application/json">{{.DataJSON}}</script>
<script>
let D = JSON.parse(document.getElementById('qmemory-data').textContent);
const INTERACTIVE = Boolean(D.interactive);
const CSRF = D.csrf_token || '';
const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
const pct = (v) => (v * 100).toFixed(1) + '%';

const toastEl = document.getElementById('toast');
let toastTimer = null;
function showToast(msg) {
  toastEl.textContent = msg;
  toastEl.classList.add('show');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => toastEl.classList.remove('show'), 2600);
}

async function apiPost(path, body) {
  const res = await fetch(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', 'X-QMemory-Token': CSRF },
    body: JSON.stringify(body || {}),
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
  return data;
}

if (INTERACTIVE) {
  document.getElementById('mode-meta').textContent = '本地交互模式（127.0.0.1 仅本机）· 实时读写 Markdown 原件';
  document.getElementById('head-actions').innerHTML =
    '<button class="btn" id="btn-fix-links">一键修复自引用断链</button>' +
    '<button class="btn ok" id="btn-refresh">刷新快照</button>';
  document.getElementById('btn-refresh').addEventListener('click', () => location.reload());
  document.getElementById('btn-fix-links').addEventListener('click', async () => {
    try {
      const r = await apiPost('/api/doctor/fix-links', {});
      showToast('断链自愈完成：修复 ' + (r.fixed ? r.fixed.length : 0) + ' 张');
      setTimeout(() => location.reload(), 600);
    } catch (e) { showToast('修复失败: ' + e.message); }
  });
}

const staleCount = D.cards.filter(c => c.stale).length;
document.getElementById('kpis').innerHTML = [
  ['活跃卡片', D.total_active, '归档 ' + D.total_archived + ' · 会话 ' + D.sessions],
  ['超期草稿 (>' + D.stale_days + 'd)', staleCount, '待重放失败 Hook: ' + D.failed_hooks],
  ['MCP 路标注入 (' + D.days + 'd)', D.mcp.handshakes, '带路标 ' + pct(D.mcp.handshake_rate) + ' · 检索命中 ' + pct(D.mcp.hit_rate)],
  ['后台沉淀 (' + D.days + 'd)', D.hook.created + '/' + D.hook.refined, '新建/更新 · 报错 ' + D.hook.errors + ' · 均耗 ' + Math.round(D.hook.avg_ms) + 'ms'],
].map(([l,v,s]) => '<div class="kpi"><div class="label">'+esc(l)+'</div><div class="val">'+esc(v)+'</div><div class="sub">'+esc(s)+'</div></div>').join('');

const maxActive = Math.max(1, ...D.projects.map(p => p.active));
const projEl = document.getElementById('projects');
const projSel = document.getElementById('f-proj');
D.projects.forEach(p => {
  const opt = document.createElement('option');
  opt.value = p.project;
  opt.textContent = p.project + ' (' + p.active + ')';
  projSel.appendChild(opt);
});
projEl.innerHTML = D.projects.length ? D.projects.map(p =>
  '<div class="bar-row" data-proj="'+esc(p.project)+'"><div class="bar-name" title="'+esc(p.project)+'">'+esc(p.project)+'</div><div class="bar-track"><div class="bar-fill" style="width:'+Math.max(4, Math.round(p.active*100/maxActive))+'%"></div></div><div class="bar-num">'+p.active+'</div></div>'
).join('') : '<div class="empty">暂无项目卡片</div>';
projEl.addEventListener('click', (e) => {
  const row = e.target.closest('.bar-row');
  if (!row) return;
  projSel.value = projSel.value === row.dataset.proj ? '' : row.dataset.proj;
  renderCards();
});

document.getElementById('chain-count').textContent = D.chains.length + ' 条';
document.getElementById('chains').innerHTML = D.chains.length ? D.chains.map(ch =>
  '<div class="chain"><div class="chain-head">'+esc(ch.project)+' / '+esc(ch.topic_key)+'</div><div class="chain-nodes">' +
  ch.nodes.map(n => '<div class="chain-node '+(n.status==='active'?'active':'')+'"><b>'+esc(n.id)+'</b><br>'+esc(n.title)+'</div>').join('<span class="chain-arrow">→</span>') +
  '</div></div>'
).join('') : '<div class="empty">暂无替代演进链（使用 supersede 更新规则后会自动串联）</div>';

const qEl = document.getElementById('q');
const typeEl = document.getElementById('f-type');
const statusEl = document.getElementById('f-status');

const drawerMask = document.getElementById('drawer-mask');
const drawerTitle = document.getElementById('drawer-title');
const drawerBody = document.getElementById('drawer-body');
const drawerActions = document.getElementById('drawer-actions');
const drawerHistory = document.getElementById('drawer-history');
document.getElementById('drawer-close').addEventListener('click', () => drawerMask.classList.remove('open'));
drawerMask.addEventListener('click', (e) => { if (e.target === drawerMask) drawerMask.classList.remove('open'); });

async function openCardDrawer(card) {
  drawerTitle.textContent = card.id + ' · ' + card.title;
  drawerBody.textContent = '加载中...';
  drawerHistory.innerHTML = '';
  drawerActions.innerHTML = '';
  drawerMask.classList.add('open');
  try {
    const res = await fetch('/api/card?id=' + encodeURIComponent(card.id));
    const data = await res.json();
    if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
    drawerBody.textContent = data.markdown || '';
    if (Array.isArray(data.history) && data.history.length) {
      drawerHistory.innerHTML = '<div class="meta" style="margin:8px 0">历史替代旧版 (' + data.history.length + ')</div>' +
        data.history.map(h => '<pre style="margin-bottom:8px">'+esc(h)+'</pre>').join('');
    }
    if (card.status === 'active') {
      const wrap = document.createElement('div');
      wrap.className = 'actions';
      if (card.maturity === 'discussed') {
        const btnP = document.createElement('button');
        btnP.className = 'btn ok';
        btnP.textContent = '晋升为 confirmed';
        btnP.onclick = async () => {
          try { await apiPost('/api/cards/promote', { id: card.id, maturity: 'confirmed' }); showToast('已晋升 ' + card.id); setTimeout(() => location.reload(), 450); }
          catch (e) { showToast('晋升失败: ' + e.message); }
        };
        wrap.appendChild(btnP);
      }
      const btnM = document.createElement('button');
      btnM.className = 'btn';
      btnM.textContent = '迁移项目';
      btnM.onclick = async () => {
        const to = prompt('输入目标项目名（如 kubo / personal）:', card.project);
        if (!to || to.trim() === '' || to.trim() === card.project) return;
        try { await apiPost('/api/cards/move', { id: card.id, to: to.trim() }); showToast('已迁至 ' + to.trim()); setTimeout(() => location.reload(), 450); }
        catch (e) { showToast('迁移失败: ' + e.message); }
      };
      wrap.appendChild(btnM);
      const btnQ = document.createElement('button');
      btnQ.className = 'btn warn';
      btnQ.textContent = '可逆隔离';
      btnQ.onclick = async () => {
        if (!confirm('确认将 ' + card.id + ' 移入 quarantine/（可随时手工移回恢复）？')) return;
        try { await apiPost('/api/cards/quarantine', { id: card.id }); showToast('已隔离 ' + card.id); setTimeout(() => location.reload(), 450); }
        catch (e) { showToast('隔离失败: ' + e.message); }
      };
      wrap.appendChild(btnQ);
      drawerActions.appendChild(wrap);
    }
  } catch (e) {
    drawerBody.textContent = '加载失败: ' + e.message;
  }
}

function renderCards() {
  const q = qEl.value.trim().toLowerCase();
  const fp = projSel.value;
  const ft = typeEl.value;
  const fs = statusEl.value;
  const list = D.cards.filter(c => {
    if (fp && c.project !== fp) return false;
    if (ft && c.type !== ft) return false;
    if (fs === 'active' && c.status !== 'active') return false;
    if (fs === 'superseded' && c.status === 'active') return false;
    if (fs === 'stale' && !c.stale) return false;
    if (q) {
      const hay = (c.id + ' ' + c.project + ' ' + c.topic_key + ' ' + c.title + ' ' + c.summary).toLowerCase();
      if (!hay.includes(q)) return false;
    }
    return true;
  });
  document.getElementById('shown-count').textContent = '显示 ' + list.length + ' / ' + D.cards.length;
  const box = document.getElementById('cards');
  if (!list.length) {
    box.innerHTML = '<div class="empty">没有匹配的卡片</div>';
    return;
  }
  box.innerHTML = list.slice(0, 200).map(c => {
    const cmd = !INTERACTIVE && c.stale ? '<div class="cmd">qmemory gc --promote '+esc(c.id)+' --maturity confirmed &nbsp;|&nbsp; qmemory gc --quarantine '+esc(c.id)+'</div>' : '';
    const act = INTERACTIVE ? '<div class="actions"><button class="btn" data-open="'+esc(c.id)+'">查看原件 / 治理</button></div>' : '';
    return '<article class="card '+(c.stale?'stale':'')+'">' +
      '<div class="card-top"><span class="card-id">'+esc(c.id)+'</span><div><span class="pill t-'+esc(c.type)+'">'+esc(c.type)+'</span> '+(c.stale?'<span class="pill m-stale">超期草稿</span>':'<span class="pill">'+esc(c.maturity)+'</span>')+'</div></div>' +
      '<div class="card-title">'+esc(c.title)+'</div>' +
      '<div class="card-sum">'+esc(c.summary)+'</div>' +
      cmd + act +
      '<div class="card-foot"><span>'+esc(c.project)+' · '+esc(c.topic_key)+'</span><span>'+esc((c.updated_at||'').slice(0,10))+'</span></div>' +
    '</article>';
  }).join('');
}

document.getElementById('cards').addEventListener('click', (e) => {
  const btn = e.target.closest('button[data-open]');
  if (!btn) return;
  const card = D.cards.find(c => c.id === btn.dataset.open);
  if (card) openCardDrawer(card);
});

[qEl, projSel, typeEl, statusEl].forEach(el => el.addEventListener('input', renderCards));
renderCards();
</script>
</body>
</html>
`
