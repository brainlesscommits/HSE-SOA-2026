package warehouse

import (
	"context"
	"fmt"
	"math"
)

const (
	Applied   = "applied"
	Duplicate = "duplicate"
	Stale     = "stale"
	Rejected  = "rejected"
)

type Stock struct {
	ProductID     string
	ZoneID        string
	Available     int64
	Reserved      int64
	OrderReserved int64
}

type Product struct {
	ID        string
	Available int64
	Reserved  int64
	Watermark int64
}

type Order struct {
	ID        string
	Status    string
	Items     []Item
	Watermark int64
}

type Plan struct {
	Outcome     string
	ErrorCode   string     `json:",omitempty"`
	ErrorReason string     `json:",omitempty"`
	Stocks      []*Stock   `json:",omitempty"`
	Products    []*Product `json:",omitempty"`
	Order       *Order     `json:",omitempty"`
}

type StateReader interface {
	Seen(context.Context, string) (bool, error)
	Product(context.Context, string) (Product, error)
	Stock(context.Context, string, string) (Stock, error)
	Order(context.Context, string) (Order, error)
}

type change struct {
	productID     string
	zoneID        string
	available     int64
	reserved      int64
	orderReserved int64
	count         *int64
}

func Reject(code string, err error) Plan {
	return Plan{Outcome: Rejected, ErrorCode: code, ErrorReason: err.Error()}
}

func BuildPlan(ctx context.Context, db StateReader, e Event) (Plan, error) {
	at, err := e.Validate()
	if err != nil {
		return Reject("VALIDATION_ERROR", err), nil
	}
	seen, err := db.Seen(ctx, e.ID)
	if err != nil {
		return Plan{}, err
	}
	if seen {
		return Plan{Outcome: Duplicate}, nil
	}
	watermark := at.UnixNano()
	plan := Plan{Outcome: Applied}
	var changes []change
	if e.Type == OrderCreated || e.Type == OrderCompleted {
		order, err := db.Order(ctx, e.OrderID)
		if err != nil {
			return Plan{}, err
		}
		if order.Watermark >= watermark {
			return Plan{Outcome: Stale}, nil
		}
		if e.Type == OrderCreated {
			if order.Status != "" {
				return Reject("STATE_ERROR", fmt.Errorf("order %s already exists", order.ID)), nil
			}
			order.Status = "CREATED"
			order.Items = e.Items
			for _, item := range order.Items {
				changes = append(changes, change{
					productID: item.ProductID, zoneID: item.ZoneID, available: -item.Quantity,
					reserved: item.Quantity, orderReserved: item.Quantity,
				})
			}
		} else {
			if order.Status != "CREATED" {
				return Reject("STATE_ERROR", fmt.Errorf("order %s is not in CREATED status", order.ID)), nil
			}
			order.Status = "COMPLETED"
			for _, item := range order.Items {
				changes = append(changes, change{
					productID: item.ProductID, zoneID: item.ZoneID,
					reserved: -item.Quantity, orderReserved: -item.Quantity,
				})
			}
		}
		order.Watermark = watermark
		plan.Order = &order
	} else {
		changes = productChanges(e)
	}

	products := make(map[string]*Product)
	for _, change := range changes {
		if products[change.productID] != nil {
			continue
		}
		product, err := db.Product(ctx, change.productID)
		if err != nil {
			return Plan{}, err
		}
		if product.Watermark >= watermark {
			return Plan{Outcome: Stale}, nil
		}
		product.Watermark = watermark
		products[product.ID] = &product
		plan.Products = append(plan.Products, &product)
	}

	type stockKey struct{ product, zone string }
	stocks := make(map[stockKey]*Stock)
	for _, change := range changes {
		key := stockKey{change.productID, change.zoneID}
		stock := stocks[key]
		if stock == nil {
			value, err := db.Stock(ctx, key.product, key.zone)
			if err != nil {
				return Plan{}, err
			}
			stock = &value
			stocks[key] = stock
			plan.Stocks = append(plan.Stocks, stock)
		}
		if err := applyChange(products[key.product], stock, change); err != nil {
			return Reject("STATE_ERROR", err), nil
		}
	}
	return plan, nil
}

func productChanges(e Event) []change {
	q := *e.Quantity
	base := change{productID: e.ProductID, zoneID: e.ZoneID}
	switch e.Type {
	case Received:
		base.available = q
	case Shipped:
		base.available = -q
	case Moved:
		return []change{
			{productID: e.ProductID, zoneID: e.FromZoneID, available: -q},
			{productID: e.ProductID, zoneID: e.ToZoneID, available: q},
		}
	case Reserved:
		base.available, base.reserved = -q, q
	case Released:
		base.available, base.reserved = q, -q
	case Counted:
		base.count = e.Quantity
	}
	return []change{base}
}

func applyChange(product *Product, stock *Stock, c change) error {
	if c.count != nil {
		c.available = *c.count - stock.Available
	}
	var ok bool
	if stock.Available, ok = addQuantity(stock.Available, c.available); !ok {
		return fmt.Errorf("available quantity outside range for %s in %s", stock.ProductID, stock.ZoneID)
	}
	if stock.Reserved, ok = addQuantity(stock.Reserved, c.reserved); !ok {
		return fmt.Errorf("reserved quantity outside range for %s in %s", stock.ProductID, stock.ZoneID)
	}
	if stock.OrderReserved, ok = addQuantity(stock.OrderReserved, c.orderReserved); !ok || stock.OrderReserved > stock.Reserved {
		return fmt.Errorf("insufficient unallocated reserve for %s in %s", stock.ProductID, stock.ZoneID)
	}
	if product.Available, ok = addQuantity(product.Available, c.available); !ok {
		return fmt.Errorf("total available quantity outside range for %s", stock.ProductID)
	}
	if product.Reserved, ok = addQuantity(product.Reserved, c.reserved); !ok {
		return fmt.Errorf("total reserved quantity outside range for %s", stock.ProductID)
	}
	return nil
}

func addQuantity(value, delta int64) (int64, bool) {
	if delta < -value || delta > math.MaxInt64-value {
		return 0, false
	}
	return value + delta, true
}
