package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// AirlineNowEST is the fixed reference timestamp specified in the Airline domain policy.
var AirlineNowEST = time.Date(2024, 5, 15, 15, 0, 0, 0, time.UTC)

// PaymentMethod stores one payment method from a user profile (gift card, credit card, certificate, paypal).
type PaymentMethod struct {
	ID     string  `json:"id"`
	Source string  `json:"source"`
	Amount float64 `json:"amount"`
}

// UserRecord caches parsed user details from get_user_details.
type UserRecord struct {
	UserID         string                   `json:"user_id"`
	Membership     string                   `json:"membership"`
	PaymentMethods map[string]PaymentMethod `json:"payment_methods"`
	Reservations   []string                 `json:"reservations"`
	Orders         []string                 `json:"orders"`
}

// ReservationRecord caches parsed airline reservation details from get_reservation_details.
type ReservationRecord struct {
	ReservationID string   `json:"reservation_id"`
	UserID        string   `json:"user_id"`
	Origin        string   `json:"origin"`
	Destination   string   `json:"destination"`
	FlightType    string   `json:"flight_type"`
	Cabin         string   `json:"cabin"`
	CreatedAt     string   `json:"created_at"`
	Insurance     string   `json:"insurance"` // "yes" | "no"
	TotalBaggages int      `json:"total_baggages"`
	NonFreeBags   int      `json:"nonfree_baggages"`
	NumPassengers int      `json:"num_passengers"`
	FlightNumbers []string `json:"flight_numbers"`
}

// OrderRecord caches parsed retail order details from get_order_details.
type OrderRecord struct {
	OrderID        string   `json:"order_id"`
	UserID         string   `json:"user_id"`
	Status         string   `json:"status"` // "pending" | "processed" | "delivered" | "cancelled" | ...
	ItemIDs        []string `json:"item_ids"`
	OrigPaymentIDs []string `json:"orig_payment_ids"`
	ModifiedOnce   bool     `json:"modified_once"`
}

// ProductVariant stores one variant item from get_product_details.
type ProductVariant struct {
	ItemID    string            `json:"item_id"`
	Options   map[string]string `json:"options"`
	Available bool              `json:"available"`
	Price     float64           `json:"price"`
}

// ProductRecord caches all variants of a retail product for deterministic variant matching.
type ProductRecord struct {
	ProductID string           `json:"product_id"`
	Name      string           `json:"name"`
	Variants  []ProductVariant `json:"variants"`
}

// ChecklistItem tracks multi-order / multi-action customer requests.
type ChecklistItem struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	Status string `json:"status"` // "pending" | "done"
}

// Ledger maintains deterministic structured session state extracted from read-tool JSON outputs.
type Ledger struct {
	Domain             string // "airline" | "retail" | ""
	Authenticated      bool
	AuthUserID         string
	Users              map[string]*UserRecord
	Reservations       map[string]*ReservationRecord
	Orders             map[string]*OrderRecord
	Products           map[string]*ProductRecord
	Checklist          []ChecklistItem
	TransferWarnedOnce bool
	PolicyChecked      map[string]bool // keyed by action+target
}

func NewLedger(domain string) *Ledger {
	return &Ledger{
		Domain:        domain,
		Users:         make(map[string]*UserRecord),
		Reservations:  make(map[string]*ReservationRecord),
		Orders:        make(map[string]*OrderRecord),
		Products:      make(map[string]*ProductRecord),
		PolicyChecked: make(map[string]bool),
	}
}

// IngestToolOutput parses JSON results from external read/write tools and keeps the ledger in sync.
func (l *Ledger) IngestToolOutput(toolName, content string) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" || strings.HasPrefix(strings.ToLower(trimmed), "error:") {
		return
	}

	switch toolName {
	case "find_user_id_by_email", "find_user_id_by_name_zip":
		// Returns a plain user_id string (possibly quoted).
		uid := strings.Trim(trimmed, `"' `)
		if uid != "" && !strings.Contains(strings.ToLower(uid), "not found") {
			l.Authenticated = true
			l.AuthUserID = uid
		}
	case "get_user_details":
		l.ingestUser(trimmed)
	case "get_reservation_details", "update_reservation_flights", "update_reservation_baggages":
		// Sync cabin/flights/baggage updates immediately after reservation mutations!
		l.ingestReservation(trimmed)
	case "get_order_details":
		l.ingestOrder(trimmed)
	case "get_product_details":
		l.ingestProduct(trimmed)
	case "modify_pending_order_items", "exchange_delivered_order_items":
		// Mark order as one-shot mutated if we can parse order_id from result.
		var m map[string]any
		if json.Unmarshal([]byte(trimmed), &m) == nil {
			if oid, ok := m["order_id"].(string); ok && oid != "" {
				if ord, exists := l.Orders[oid]; exists {
					ord.ModifiedOnce = true
					if st, ok := m["status"].(string); ok && st != "" {
						ord.Status = st
					}
				}
			}
		}
	}
}

func (l *Ledger) ingestUser(raw string) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return
	}
	uid, _ := m["user_id"].(string)
	if uid == "" {
		return
	}
	rec := &UserRecord{
		UserID:         uid,
		PaymentMethods: make(map[string]PaymentMethod),
	}
	if mem, ok := m["membership"].(string); ok {
		rec.Membership = strings.ToLower(strings.TrimSpace(mem))
	}
	if pms, ok := m["payment_methods"].(map[string]any); ok {
		for id, v := range pms {
			pmObj, ok := v.(map[string]any)
			if !ok {
				continue
			}
			pm := PaymentMethod{ID: id}
			if src, ok := pmObj["source"].(string); ok {
				pm.Source = src
			}
			if amt, ok := pmObj["amount"].(float64); ok {
				pm.Amount = amt
			} else if bal, ok := pmObj["balance"].(float64); ok {
				pm.Amount = bal
			}
			rec.PaymentMethods[id] = pm
		}
	}
	if resList, ok := m["reservations"].([]any); ok {
		for _, r := range resList {
			if s, ok := r.(string); ok {
				rec.Reservations = append(rec.Reservations, s)
			}
		}
	}
	if ordList, ok := m["orders"].([]any); ok {
		for _, o := range ordList {
			if s, ok := o.(string); ok {
				rec.Orders = append(rec.Orders, s)
			}
		}
	}
	l.Users[uid] = rec
}

func (l *Ledger) ingestReservation(raw string) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return
	}
	rid, _ := m["reservation_id"].(string)
	if rid == "" {
		return
	}
	rec := &ReservationRecord{
		ReservationID: rid,
	}
	rec.UserID, _ = m["user_id"].(string)
	rec.Origin, _ = m["origin"].(string)
	rec.Destination, _ = m["destination"].(string)
	rec.FlightType, _ = m["flight_type"].(string)
	if c, ok := m["cabin"].(string); ok {
		rec.Cabin = strings.ToLower(strings.TrimSpace(c))
	}
	rec.CreatedAt, _ = m["created_at"].(string)
	if ins, ok := m["insurance"].(string); ok {
		rec.Insurance = strings.ToLower(strings.TrimSpace(ins))
	}
	if tb, ok := m["total_baggages"].(float64); ok {
		rec.TotalBaggages = int(tb)
	}
	if nf, ok := m["nonfree_baggages"].(float64); ok {
		rec.NonFreeBags = int(nf)
	}
	if pax, ok := m["passengers"].([]any); ok {
		rec.NumPassengers = len(pax)
	}
	if fls, ok := m["flights"].([]any); ok {
		for _, f := range fls {
			if fm, ok := f.(map[string]any); ok {
				if fn, ok := fm["flight_number"].(string); ok {
					rec.FlightNumbers = append(rec.FlightNumbers, fn)
				}
			}
		}
	}
	l.Reservations[rid] = rec
}

func (l *Ledger) ingestOrder(raw string) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return
	}
	oid, _ := m["order_id"].(string)
	if oid == "" {
		return
	}
	rec := &OrderRecord{
		OrderID: oid,
	}
	rec.UserID, _ = m["user_id"].(string)
	if st, ok := m["status"].(string); ok {
		rec.Status = strings.ToLower(strings.TrimSpace(st))
	}
	if items, ok := m["items"].([]any); ok {
		for _, it := range items {
			if im, ok := it.(map[string]any); ok {
				if iid, ok := im["item_id"].(string); ok {
					rec.ItemIDs = append(rec.ItemIDs, iid)
				}
			}
		}
	}
	if ph, ok := m["payment_history"].([]any); ok {
		for _, p := range ph {
			if pm, ok := p.(map[string]any); ok {
				if pid, ok := pm["payment_method_id"].(string); ok {
					rec.OrigPaymentIDs = append(rec.OrigPaymentIDs, pid)
				}
			}
		}
	}
	if existing, ok := l.Orders[oid]; ok && existing.ModifiedOnce {
		rec.ModifiedOnce = true
	}
	l.Orders[oid] = rec
}

func (l *Ledger) ingestProduct(raw string) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return
	}
	pid, _ := m["product_id"].(string)
	if pid == "" {
		return
	}
	rec := &ProductRecord{ProductID: pid}
	rec.Name, _ = m["name"].(string)
	if vars, ok := m["variants"].(map[string]any); ok {
		for iid, v := range vars {
			vm, ok := v.(map[string]any)
			if !ok {
				continue
			}
			pv := ProductVariant{
				ItemID:  iid,
				Options: make(map[string]string),
			}
			if idStr, ok := vm["item_id"].(string); ok && idStr != "" {
				pv.ItemID = idStr
			}
			if av, ok := vm["available"].(bool); ok {
				pv.Available = av
			}
			if pr, ok := vm["price"].(float64); ok {
				pv.Price = pr
			}
			if opts, ok := vm["options"].(map[string]any); ok {
				for k, ov := range opts {
					pv.Options[strings.ToLower(strings.TrimSpace(k))] = strings.ToLower(strings.TrimSpace(fmt.Sprintf("%v", ov)))
				}
			}
			rec.Variants = append(rec.Variants, pv)
		}
	}
	l.Products[pid] = rec
}

// Within24HoursOfAirlineNow checks whether created_at (e.g. "2024-05-14T16:30:00") is within 24h of 2024-05-15 15:00:00 EST.
func Within24HoursOfAirlineNow(createdAt string) (bool, bool) {
	s := strings.TrimSpace(createdAt)
	if s == "" {
		return false, false
	}
	layouts := []string{
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		time.RFC3339,
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			diff := AirlineNowEST.Sub(t)
			return diff >= 0 && diff <= 24*time.Hour, true
		}
	}
	return false, false
}

// FreeBagsPerPassenger returns the exact Airline policy free checked-bag allowance per passenger.
func FreeBagsPerPassenger(membership, cabin string) int {
	mem := strings.ToLower(strings.TrimSpace(membership))
	cab := strings.ToLower(strings.TrimSpace(cabin))
	base := 0
	switch cab {
	case "basic_economy", "basic economy":
		base = 0
	case "economy":
		base = 1
	case "business":
		base = 2
	}
	switch mem {
	case "silver":
		base += 1
	case "gold":
		base += 2
	}
	return base
}
