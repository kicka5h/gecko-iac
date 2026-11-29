package foss

import (
	"fmt"

	"github.com/gecko-iac/gecko/internal/core"
)

// compareField compares a single field between current and desired inputs,
// returning any detected changes.
func compareField(field string, current, desired core.Inputs) []core.FieldChange {
	dv, desiredHas := desired[field]
	cv, currentHas := current[field]

	if desiredHas && !currentHas {
		return []core.FieldChange{{Field: field, Kind: core.ChangeAdd, NewValue: dv}}
	}
	if !desiredHas && currentHas {
		return []core.FieldChange{{Field: field, Kind: core.ChangeDelete, OldValue: cv}}
	}
	if desiredHas && currentHas && fmt.Sprintf("%v", cv) != fmt.Sprintf("%v", dv) {
		return []core.FieldChange{{Field: field, Kind: core.ChangeUpdate, OldValue: cv, NewValue: dv}}
	}
	return nil
}

// compareDeclared reports a change only for a field the configuration
// declares. A field the user left out is not managed by Gecko: the provider
// chose its value (an assigned address range, a default size), and reading
// that value back from the API must not be planned as "remove this field".
func compareDeclared(field string, current, desired core.Inputs) []core.FieldChange {
	dv, declared := desired[field]
	if !declared {
		return nil
	}
	cv, known := current[field]
	if !known {
		return []core.FieldChange{{Field: field, Kind: core.ChangeAdd, NewValue: dv}}
	}
	if fmt.Sprintf("%v", cv) != fmt.Sprintf("%v", dv) {
		return []core.FieldChange{{Field: field, Kind: core.ChangeUpdate, OldValue: cv, NewValue: dv}}
	}
	return nil
}

// toInt converts an interface{} value to an int, handling common numeric types.
func toInt(v interface{}) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	}
	return 0, false
}

// getStringInputFallback returns the string value for a key from inputs,
// or a fallback if the key is missing or empty.
func getStringInputFallback(inputs core.Inputs, key, fallback string) string {
	if v, ok := inputs[key].(string); ok && v != "" {
		return v
	}
	return fallback
}

// errNotUpdatable is returned by Update for a resource type that has no
// in-place change. Reporting success there would record the new
// configuration in state while the real resource stayed as it was.
func errNotUpdatable(provider, what string) error {
	return fmt.Errorf("%s: %s cannot be changed in place. Remove it and create it again to apply the change", provider, what)
}
