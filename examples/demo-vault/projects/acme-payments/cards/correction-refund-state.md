---
id: correction-refund-state
project: acme-payments
topic_key: refunds/lifecycle
type: correction
status: active
maturity: confirmed
valid_from: "2025-05-20T08:30:00Z"
tags: [refund, pending, HTTP-202]
sources: []
updated_at: "2025-05-20T08:30:00Z"
---

# 退款受理仍在处理中 · Refund pending

## 要点
- [结论] HTTP 202 只将退款标为 pending。收到成功事件或查单确认后才能显示已退款。 Keep the refund pending after HTTP 202. Show success only after a confirmed event or status lookup.
- [原因] 异步受理后仍可能被拒绝。 An accepted request can still fail during processing.
- [已排除/踩坑] 不要依据请求受理时间填写到账时间。 The acceptance timestamp cannot establish settlement time.

## 验收 · Acceptance

先返回 202，再投递失败事件。页面从处理中变为失败，全程不显示已退款。 Return 202 followed by a failure event. The view goes from pending to failed without showing success.
