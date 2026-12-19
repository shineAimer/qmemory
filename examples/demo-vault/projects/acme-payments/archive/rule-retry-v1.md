---
id: rule-retry-v1
project: acme-payments
topic_key: checkout/retry
type: rule
status: superseded
maturity: implemented
valid_from: "2025-03-02T09:00:00Z"
valid_until: "2025-05-12T09:00:00Z"
superseded_by: rule-retry-v2
tags: [checkout, timeout, v1]
sources: []
updated_at: "2025-05-12T09:00:00Z"
---

# 旧版超时重试 · Legacy timeout retries

## 要点
- [结论] 仅供历史排查。旧版在请求超时后新建支付尝试，最多重试一次。 Historical only. On timeout, v1 opened one fresh payment attempt.
- [原因] 早期模拟器在超时前总会回滚。 The first simulator always rolled back before a timeout.
- [已排除/踩坑] 提交后丢失回包时，两个尝试都会入账。 A lost response after commit could leave two charges.
- [演进关联] 已被新卡 [[rule-retry-v2]] 替代

## 回放记录 · Replay

模拟首笔扣款成功后丢弃响应。旧客户端再发一次，账本出现两笔。 Drop the first reply after commit. The legacy client retries and the ledger shows two entries.
