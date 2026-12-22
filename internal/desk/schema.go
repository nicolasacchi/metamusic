package desk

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
	editInfoShape      EditInfo
	ownerVerdictShape  OwnerVerdict
	criticVerdictShape CriticVerdict
)

// Schema implements huma.SchemaProvider: Plan.edit is null unless the plan is an edit.
func (EditInfo) Schema(r huma.Registry) *huma.Schema { return nullableObject[editInfoShape](r) }

// Schema implements huma.SchemaProvider: Verdicts.owner is null until the Owner speaks.
func (OwnerVerdict) Schema(r huma.Registry) *huma.Schema { return nullableObject[ownerVerdictShape](r) }

// Schema implements huma.SchemaProvider: Verdicts.critic is null until the critic speaks.
func (CriticVerdict) Schema(r huma.Registry) *huma.Schema {
	return nullableObject[criticVerdictShape](r)
}
