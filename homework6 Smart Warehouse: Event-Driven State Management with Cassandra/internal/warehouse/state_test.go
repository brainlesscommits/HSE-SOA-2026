package warehouse

import (
	"context"
	"testing"
	"time"
)

type memoryState struct {
	products map[string]Product
	stocks   map[[2]string]Stock
	orders   map[string]Order
	seen     map[string]bool
}

func (s memoryState) Seen(_ context.Context, id string) (bool, error) {
	return s.seen[id], nil
}

func (s memoryState) Product(_ context.Context, id string) (Product, error) {
	p := s.products[id]
	p.ID = id
	return p, nil
}

func (s memoryState) Stock(_ context.Context, product, zone string) (Stock, error) {
	stock := s.stocks[[2]string{product, zone}]
	stock.ProductID, stock.ZoneID = product, zone
	return stock, nil
}

func (s memoryState) Order(_ context.Context, id string) (Order, error) {
	order := s.orders[id]
	order.ID = id
	return order, nil
}

func TestBuildPlanMultiZoneOrder(t *testing.T) {
	latest := time.Date(2026, 4, 1, 12, 5, 0, 0, time.UTC)
	s := memoryState{
		products: map[string]Product{
			"sku": {Available: 70, Reserved: 4, Watermark: latest.UnixNano()},
		},
		stocks: map[[2]string]Stock{
			{"sku", "a"}: {Available: 50, Reserved: 4},
			{"sku", "b"}: {Available: 20},
		},
		orders: make(map[string]Order),
		seen:   make(map[string]bool),
	}
	create := Event{
		ID: "create", Type: OrderCreated, Timestamp: latest.Add(time.Minute).Format(time.RFC3339),
		OrderID: "order", Items: []Item{{"sku", "a", 9}, {"sku", "a", 6}, {"sku", "b", 20}},
	}
	build := func(event Event, want string) Plan {
		t.Helper()
		p, err := BuildPlan(context.Background(), s, event)
		if err != nil || p.Outcome != want {
			t.Fatalf("%s: got %+v and %v, want %s", event.Type, p, err, want)
		}
		return p
	}
	bad := create
	bad.Items = append(append([]Item(nil), create.Items...), Item{"sku", "b", 1})
	if plan := build(bad, Rejected); plan.Order != nil || len(plan.Stocks) != 0 {
		t.Fatalf("rejected order has pending writes: %+v", plan)
	}
	stale := create
	stale.Timestamp = latest.Format(time.RFC3339)
	build(stale, Stale)

	plan := build(create, Applied)
	if len(plan.Stocks) != 2 || len(plan.Products) != 1 || plan.Products[0].Available != 35 || plan.Products[0].Reserved != 39 {
		t.Fatalf("unexpected create plan: %+v", plan)
	}
	if plan.Stocks[0].Available != 35 || plan.Stocks[0].OrderReserved != 15 || plan.Stocks[1].Available != 0 {
		t.Fatalf("unexpected zone changes: %+v %+v", plan.Stocks[0], plan.Stocks[1])
	}
	for _, stock := range plan.Stocks {
		s.stocks[[2]string{stock.ProductID, stock.ZoneID}] = *stock
	}
	s.products["sku"] = *plan.Products[0]
	s.orders["order"] = *plan.Order
	s.seen[create.ID] = true
	build(create, Duplicate)

	quantity := int64(5)
	next := latest.Add(2 * time.Minute).Format(time.RFC3339)
	build(Event{ID: "release", Type: Released, Timestamp: next, ProductID: "sku", ZoneID: "a", Quantity: &quantity}, Rejected)
	plan = build(Event{ID: "complete", Type: OrderCompleted, Timestamp: next, OrderID: "order"}, Applied)
	if plan.Order.Status != "COMPLETED" || plan.Products[0].Available != 35 || plan.Products[0].Reserved != 4 {
		t.Fatalf("unexpected completion: %+v %+v", plan.Order, plan.Products[0])
	}
}
