package security

import (
	"errors"
	"strings"
	"testing"
)

// nestedSchema builds the depth boundary shape: a chain of nested
// arrays with the leaf at exactly d levels below the root.
func nestedSchema(depth int) any {
	var node any = "leaf"
	for i := 1; i < depth; i++ {
		node = []any{node}
	}
	return node
}

// The depth bound admits exactly MaxSchemaDepth and rejects one more.
func TestValidateSchemaDepthBoundary(t *testing.T) {
	if err := ValidateSchema(nestedSchema(MaxSchemaDepth)); err != nil {
		t.Fatalf("depth %d rejected: %v", MaxSchemaDepth, err)
	}
	err := ValidateSchema(nestedSchema(MaxSchemaDepth + 1))
	if !errors.Is(err, ErrSchemaTooDeep) {
		t.Fatalf("depth %d err = %v, want ErrSchemaTooDeep", MaxSchemaDepth+1, err)
	}
}

// Size is not a bound: more nodes and longer strings than any former
// cap pass, for values and for keys alike. Depth is the only limit
// (TestValidateSchemaDepthBoundary).
func TestValidateSchemaAdmitsLargeValues(t *testing.T) {
	// The root, one inner array and 8,191 leaves: 8,193 nodes.
	wide := []any{make([]any, 8191)}
	long := strings.Repeat("a", (16<<10)+1)
	for _, value := range []any{
		wide,
		map[string]any{"description": long},
		map[string]any{long: "x"},
	} {
		if err := ValidateSchema(value); err != nil {
			t.Fatalf("rejected: %v", err)
		}
	}
}

// A plain scalar schema and non-schema scalars pass: the validator
// bounds work, it does not judge shape.
func TestValidateSchemaAcceptsScalars(t *testing.T) {
	for _, v := range []any{nil, true, float64(1), "text", []any{}, map[string]any{}} {
		if err := ValidateSchema(v); err != nil {
			t.Fatalf("%v rejected: %v", v, err)
		}
	}
}
