package warehouse

import (
	"fmt"
	"strings"
	"time"
)

const (
	Received       = "PRODUCT_RECEIVED"
	Shipped        = "PRODUCT_SHIPPED"
	Moved          = "PRODUCT_MOVED"
	Reserved       = "PRODUCT_RESERVED"
	Released       = "PRODUCT_RELEASED"
	Counted        = "INVENTORY_COUNTED"
	OrderCreated   = "ORDER_CREATED"
	OrderCompleted = "ORDER_COMPLETED"

	MaxOrderItems = 20
)

type Item struct {
	ProductID string `json:"product_id" avro:"product_id"`
	ZoneID    string `json:"zone_id" avro:"zone_id"`
	Quantity  int64  `json:"quantity" avro:"quantity"`
}

type Event struct {
	ID         string  `json:"event_id" avro:"event_id"`
	Type       string  `json:"event_type" avro:"event_type"`
	Timestamp  string  `json:"timestamp" avro:"timestamp"`
	ProductID  string  `json:"product_id" avro:"product_id"`
	ZoneID     string  `json:"zone_id" avro:"zone_id"`
	FromZoneID string  `json:"from_zone_id" avro:"from_zone_id"`
	ToZoneID   string  `json:"to_zone_id" avro:"to_zone_id"`
	Quantity   *int64  `json:"quantity" avro:"quantity"`
	OrderID    string  `json:"order_id" avro:"order_id"`
	Items      []Item  `json:"items" avro:"items"`
	SupplierID *string `json:"supplier_id" avro:"supplier_id"`
}

func validID(id string) bool {
	return id != "" && len(id) <= 128 && strings.TrimSpace(id) == id
}

func (e Event) Validate() (time.Time, error) {
	at, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	if err != nil || !time.Unix(0, at.UnixNano()).Equal(at) || at.UnixNano() <= 0 {
		return time.Time{}, fmt.Errorf("timestamp must be an RFC3339 time within the supported range after 1970")
	}
	if !validID(e.ID) {
		return time.Time{}, fmt.Errorf("invalid event_id")
	}
	if e.SupplierID != nil && (e.Type != Received || !validID(*e.SupplierID)) {
		return time.Time{}, fmt.Errorf("supplier_id must be a valid identifier on PRODUCT_RECEIVED")
	}

	switch e.Type {
	case OrderCreated:
		if !validID(e.OrderID) || len(e.Items) < 1 || len(e.Items) > MaxOrderItems {
			return time.Time{}, fmt.Errorf("order_id and 1 to %d order items are required", MaxOrderItems)
		}
		for _, item := range e.Items {
			if !validID(item.ProductID) || !validID(item.ZoneID) || item.Quantity <= 0 {
				return time.Time{}, fmt.Errorf("every order item requires product_id, zone_id and a positive quantity")
			}
		}
	case OrderCompleted:
		if !validID(e.OrderID) {
			return time.Time{}, fmt.Errorf("order_id is required")
		}
	case Received, Shipped, Reserved, Released, Counted, Moved:
		if !validID(e.ProductID) {
			return time.Time{}, fmt.Errorf("invalid product_id")
		}
		if e.Type == Moved {
			if !validID(e.FromZoneID) || !validID(e.ToZoneID) || e.FromZoneID == e.ToZoneID {
				return time.Time{}, fmt.Errorf("movement requires two distinct zones")
			}
		} else if !validID(e.ZoneID) {
			return time.Time{}, fmt.Errorf("invalid zone_id")
		}
		if e.Quantity == nil {
			return time.Time{}, fmt.Errorf("quantity is required")
		}
		if *e.Quantity < 0 || (*e.Quantity == 0 && e.Type != Counted) {
			return time.Time{}, fmt.Errorf("invalid quantity %d for %s", *e.Quantity, e.Type)
		}
	default:
		return time.Time{}, fmt.Errorf("unknown event_type")
	}
	return at, nil
}
