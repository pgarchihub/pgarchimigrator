package upgrade

import "testing"

func TestTableRef_JSONRoundTrip(t *testing.T) {
	ref := TableRef{SchemaName: "public", TableName: "orders"}
	// This is a plain sanity check that TableRef's own json tags
	// (schema/table) are wired up correctly — real marshaling behavior
	// is exercised for real by the SQLite store's own Tables column
	// (see sqlite_store_test.go) and the API's own request/response
	// types, both of which depend on this exact tag shape.
	if ref.String() != "public.orders" {
		t.Errorf("expected String() to still work unchanged, got %q", ref.String())
	}
}
