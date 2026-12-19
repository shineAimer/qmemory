---
id: bugfix-webhook-replay
project: acme-payments
topic_key: webhooks/dedup
type: bugfix
status: active
maturity: verified
valid_from: "2025-05-15T14:00:00Z"
tags: [webhook, event_id, replay]
sources: []
updated_at: "2025-05-15T14:00:00Z"
---

# 回调重放重复记账 · Webhook replay

## 要点
- [结论] 同一事务内登记 event_id 并写账本，重复事件直接确认。 Record the event ID and ledger entry atomically. Acknowledge duplicates without posting again.
- [原因] 旧逻辑先查后写，两个并行消费者都读到了空记录。 Two workers passed the old read-before-write check.
- [已排除/踩坑] 按支付编号去重会吞掉同一支付的后续退款事件。 Deduplicating by payment ID would suppress a later refund.

## 回归用例 · Regression

同时投递两份相同事件，再发一个退款事件。最终应有一笔扣款和一笔退款。 Deliver the same event twice concurrently, then a distinct refund. Expect one charge and one refund.
