package security

import (
	"errors"
	"fmt"
)

// MaxSchemaDepth bounds schema nesting. A tool with a deeper value is
// skipped from its server's listing and reported with a reason — never
// truncated.
const MaxSchemaDepth = 32

// ErrSchemaTooDeep: nesting exceeded MaxSchemaDepth.
var ErrSchemaTooDeep = errors.New("schema too deep")

// ValidateSchema walks a decoded JSON value (as produced by
// json.Unmarshal into any) and enforces the depth bound. It resolves
// nothing: schemas may not trigger network or filesystem reads, so
// $ref is data, not a fetch.
func ValidateSchema(node any) error {
	return walkSchema(node, 1)
}

// walkSchema visits one value, bounding depth.
func walkSchema(node any, depth int) error {
	if depth > MaxSchemaDepth {
		return fmt.Errorf("%w: depth > %d", ErrSchemaTooDeep, MaxSchemaDepth)
	}
	switch value := node.(type) {
	case map[string]any:
		for _, v := range value {
			if err := walkSchema(v, depth+1); err != nil {
				return err
			}
		}
	case []any:
		for _, v := range value {
			if err := walkSchema(v, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}
