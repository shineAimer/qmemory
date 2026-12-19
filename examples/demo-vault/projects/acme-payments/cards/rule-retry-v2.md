---
id: rule-retry-v2
project: acme-payments
topic_key: checkout/retry
type: rule
status: active
maturity: verified
valid_from: "2025-05-12T09:00:00Z"
supersedes: rule-retry-v1
tags: [checkout, idempotency, timeout]
sources: []
updated_at: "2025-05-12T09:00:00Z"
---

# 支付超时保留幂等键 · Retry safely

## 要点
- [结论] 先查原尝试。结果仍未知时，以相同请求体和原 idempotency_key 重发。 Check the attempt first. If unresolved, replay the same payload with the same key.
- [原因] 超时只代表未收到响应，扣款可能已提交。 A timeout can hide a committed charge.
- [已排除/踩坑] 相同键配不同金额应返回 HTTP 409，禁止用新键绕过冲突。 A changed amount returns HTTP 409. Never rotate the key to bypass it.
- [演进关联] 替代旧卡 [[rule-retry-v1]]

## 回归用例 · Regression

扣款成功后丢弃响应，再重放原请求两次。断言三次请求对应同一支付编号，账本只有一笔。 Drop the first reply after commit and replay twice. Expect one payment ID and one ledger entry.
