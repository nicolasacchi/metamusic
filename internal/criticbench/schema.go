package criticbench

import (
	"reflect"

	"github.com/danielgtaylor/huma/v2"
)

// nullableObject: see library.nullableObject (the repo convention for objects that may be JSON null).
func nullableObject[T any](r huma.Registry) *huma.Schema {
	cp := *huma.SchemaFromType(r, reflect.TypeFor[T]())
	cp.Nullable = true
	return &cp
}

type (
	scoreShape    Score
	slotBiasShape SlotBiasOf
)

// Schema implements huma.SchemaProvider: a critic that is not compared on a reference has a null score.
func (Score) Schema(r huma.Registry) *huma.Schema { return nullableObject[scoreShape](r) }

// Schema implements huma.SchemaProvider: Critic.slot_bias is null for a critic without duel verdicts.
func (SlotBiasOf) Schema(r huma.Registry) *huma.Schema { return nullableObject[slotBiasShape](r) }
