---
name: retail-sop
description: Retail order authentication, pending order modification/cancellation, delivered order return/exchange, and deterministic variant lookup SOP.
triggers: ["retail", "pending order", "delivered order", "exchange_delivered_order_items", "return_delivered_order_items"]
tools: ["policy_check_action", "calc_service_math", "service_checklist"]
---
# Retail Customer-Service SOP

## 1. Mandatory Authentication Gate
- Always authenticate the user first via `find_user_id_by_email` or `find_user_id_by_name_zip` — even if they already gave their `user_id`.

## 2. Orthogonal Tool Boundaries
- **Standard arithmetic** (exchange price differences, totals): use the environment's `calculate` tool directly.
- **`calc_service_math(kind="find_variant")`**: when `get_product_details` returns many variants, use `find_variant` with `product_id` + desired `options` (e.g. `{"color":"blue","size":"L"}`) to deterministically locate the exact `available=true` `item_id` and price — prevents mixing up `item_id`s across multi-item exchanges!
- **`policy_check_action`**: call once before a write action if you need to verify order status, cancel reason, or gift card balance.
- **`service_checklist`**: use when the user asks for **2+ separate orders/actions** (e.g., address change + return + exchange) so nothing is missed.

## 3. One-Shot Mutation Rule
- `modify_pending_order_items` and `exchange_delivered_order_items` can ONLY be called **ONCE per order**! Collect ALL items to modify/exchange in that order into a single call, confirm the user has no other items for that order, list all exact details + payment/refund method, and obtain explicit `yes` before calling.
