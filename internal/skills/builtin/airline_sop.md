---
name: airline-sop
description: Airline booking, flight modification, cancellation, baggage, and compensation SOP with deterministic policy verification.
triggers: ["airline", "reservation", "basic economy", "checked bag", "travel certificate"]
tools: ["policy_check_action", "calc_service_math", "service_checklist", "rank_options"]
---
# Airline Customer-Service SOP

## 1. Orthogonal Tool Boundaries (Avoid Redundant Calls)
- **Standard arithmetic** (sums, price differences): use the environment's `calculate` tool directly.
- **`rank_options`** (general deterministic sorter): whenever the user asks for the **cheapest / earliest / latest** flight among 3+ candidate itineraries, pass ALL candidate combinations (with their `total_price` for the requested cabin) to `rank_options(sort_by="total_price", order="asc")` so you never accidentally pick a more expensive itinerary!
- **`policy_check_action`** (call **once per reservation** right before an irreversible `cancel_reservation`, `update_reservation_flights`, or `send_certificate`): verifies the 24h window (`2024-05-15 15:00:00 EST`), cabin/upgrade rules, and payment eligibility.
  - **CRITICAL for `basic_economy` cabin upgrades**: always pass `new_cabin="economy"` (or `"business"`). Basic economy CANNOT change flights while staying basic economy, but **CAN** upgrade cabin via `update_reservation_flights`.
- **`calc_service_math`**: use ONLY for **free baggage allowance** (`kind="baggage"`), **compensation amount** (`kind="compensation"`), or **filtering eligible gift cards/credit cards** (`kind="payment_check"`, `for_modification=true` excludes travel certificates!).
- **`service_checklist`**: use ONLY when the user requests changes across **2+ separate reservations** so none are missed.

## 2. High-Risk Policy Traps
- **Cancellation 4-of-1 Rule**: Allowed ONLY if (a) booked within 24h of `2024-05-15 15:00:00 EST`, OR (b) airline cancelled the flight, OR (c) `business` cabin, OR (d) `insurance=yes` AND reason is health/weather.
  - **CRITICAL**: `get_reservation_details` does **NOT** include live flight status! Before denying a cancellation because >24h / non-business / no insurance, ALWAYS check whether any flight in that reservation was cancelled by the airline (e.g. via `get_flight_status` or `search_direct_flight`). Only deny after confirming the flight was NOT cancelled by the airline!
- **Modification Payments**: For `update_reservation_flights` / `update_reservation_baggages`, ONLY a single `gift_card` (with sufficient balance) or `credit_card` is allowed — NEVER pass a `certificate`!
- **Anti-Premature-Transfer**: Do NOT transfer to a human agent unless a flight segment has already been flown or the request is strictly outside all tools/policy.
- **Explicit Confirmation**: List exact reservation ID, flights/dates, cabin, baggage, price difference, and exact payment method ID, and obtain explicit user `yes` before calling any write tool.
