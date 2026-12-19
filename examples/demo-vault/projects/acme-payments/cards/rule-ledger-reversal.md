---
id: rule-ledger-reversal
project: acme-payments
topic_key: ledger/reconciliation
type: rule
status: active
maturity: verified
valid_from: "2025-05-22T16:00:00Z"
tags: [ledger, reversal, audit]
sources: []
updated_at: "2025-05-22T16:00:00Z"
---

# 已入账冲正须留痕 · Linked reversals

## 要点
- [结论] 冲正追加等额反向分录，用 reversal_of 关联原分录。 Append an opposite entry for the same amount and reference the original via reversal_of.
- [原因] 保留原始记录才能重建历史对账单。 Keeping the original makes historical statements reproducible.
- [已排除/踩坑] 禁止删除原分录或直接覆盖金额。 Never delete a posted entry or overwrite its amount.

## 核对 · Check

原分录为 +1250，冲正为 −1250。余额变化为零，明细仍有两条。 Posting +1250 and reversing −1250 nets to zero with two visible entries.
