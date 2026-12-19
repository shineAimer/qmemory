---
id: decision-amount-minor
project: acme-payments
topic_key: ledger/precision
type: decision
status: active
maturity: implemented
valid_from: "2025-04-04T10:00:00Z"
tags: [ledger, currency, amount_minor]
sources: []
updated_at: "2025-04-04T10:00:00Z"
---

# 金额用最小单位整数 · Minor units

## 要点
- [结论] 账本同时保存 currency 和整数 amount_minor，展示层按币种精度格式化。 Store currency with integer minor units. Apply the currency scale only for display.
- [原因] 二进制浮点累加会产生舍入差异。 Binary floating point can introduce rounding drift.
- [已排除/踩坑] 不能假设所有币种都保留两位小数。 A fixed two-decimal scale fails for zero-decimal currencies.

## 示例 · Example

同一个整数 1250 在两位精度下显示 12.50，在零位精度下显示 1250。 The same integer 1250 renders as 12.50 at scale two and 1250 at scale zero.
