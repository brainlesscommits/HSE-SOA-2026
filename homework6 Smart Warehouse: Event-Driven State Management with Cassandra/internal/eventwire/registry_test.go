package eventwire

import (
	"fmt"
	"testing"

	"github.com/hamba/avro/v2"

	"smart-warehouse/internal/warehouse"
)

func TestEncodeDecodeBothWriterSchemas(t *testing.T) {
	r := Registry{byVersion: make(map[int]codec), byID: make(map[uint32]codec)}
	for _, version := range []int{1, 2} {
		definition, err := schemas.ReadFile(fmt.Sprintf("schemas/warehouse-event-v%d.avsc", version))
		if err != nil {
			t.Fatal(err)
		}
		schema, err := avro.Parse(string(definition))
		if err != nil {
			t.Fatal(err)
		}
		entry := codec{version: version, id: uint32(version + 10), schema: schema}
		r.byVersion[version] = entry
		r.byID[entry.id] = entry
	}

	quantity := int64(50)
	supplier := "SUP-001"
	event := warehouse.Event{
		ID: "receipt-1", Type: warehouse.Received, Timestamp: "2026-04-01T12:00:00Z",
		ProductID: "SKU-001", ZoneID: "ZONE-A", Quantity: &quantity, SupplierID: &supplier,
	}
	if _, err := r.Encode(1, event); err == nil {
		t.Fatal("V1 accepted supplier_id")
	}
	for _, version := range []int{2, 1, 2} {
		input := event
		if version == 1 {
			input.SupplierID = nil
		}
		value, err := r.Encode(version, input)
		if err != nil {
			t.Fatal(err)
		}
		got, gotVersion, err := r.Decode(value)
		if err != nil {
			t.Fatal(err)
		}
		if gotVersion != version || got.ID != input.ID || got.Quantity == nil || *got.Quantity != quantity {
			t.Fatalf("decoded version %d event %+v", gotVersion, got)
		}
		if (version == 1 && got.SupplierID != nil) || (version == 2 && (got.SupplierID == nil || *got.SupplierID != supplier)) {
			t.Fatalf("incorrect supplier_id in V%d: %v", version, got.SupplierID)
		}
	}
}
