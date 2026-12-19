---
id: decision-batch-draft
project: acme-payments
topic_key: reports/batching
type: decision
status: active
maturity: discussed
valid_from: "2025-03-20T12:00:00Z"
tags: [draft, export, batch]
sources: []
updated_at: "2025-03-20T12:00:00Z"
---

# 对账导出分批草案 · Export proposal

## 要点
- [结论] 待讨论。拟按每批 500 行导出大型对账单，暂未启用。 Draft only. A batch size of 500 rows for large statement exports is under consideration.
- [原因] 单次加载整份月报会增加内存峰值。 Loading a full monthly report at once raises peak memory usage.
- [已排除/踩坑] 尚未验证跨批分页是否会漏行，不能作为默认值。 Pagination gaps remain untested. Do not use this as a default.

## 待验证 · Open question

导出期间新增分录时，固定快照能否保证逐行一致？ Can a fixed snapshot preserve every row when new entries arrive mid-export?
