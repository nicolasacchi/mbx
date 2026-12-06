package aliases

import (
	"reflect"
	"testing"
)

// TestStoreAll_AlphabeticalByKey pins All()'s deterministic order: sorted by
// the (slugified) map key, independent of insertion order. `mbx aliases
// list` renders this slice as-is.
func TestStoreAll_AlphabeticalByKey(t *testing.T) {
	s := &Store{}
	for i, name := range []string{"funnel", "Orders By Product", "cr-desktop", "a", "minsan_by_product", "b2", "b10"} {
		s.Set(Alias{Alias: name, CardID: i + 1})
	}

	var got []string
	for _, a := range s.All() {
		got = append(got, Slug(a.Alias))
	}
	// Plain byte-wise string order: "b10" < "b2".
	want := []string{"a", "b10", "b2", "cr-desktop", "funnel", "minsan-by-product", "orders-by-product"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("All() order = %v, want %v", got, want)
	}
}

// TestStoreAll_Empty pins that an empty (or zero-value) store yields an
// empty, non-nil slice — `aliases list` marshals it as [] rather than null.
func TestStoreAll_Empty(t *testing.T) {
	for _, s := range []*Store{{}, {Aliases: map[string]Alias{}}} {
		got := s.All()
		if got == nil || len(got) != 0 {
			t.Errorf("All() on an empty store = %#v, want an empty non-nil slice", got)
		}
	}
}
