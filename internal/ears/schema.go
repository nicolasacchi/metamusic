package ears

import (
	"reflect"

	"github.com/danielgtaylor/huma/v2"

	"github.com/nicolasacchi/metamusic/internal/ears/tierb"
	"github.com/nicolasacchi/metamusic/internal/ladder"
)

// nullableObject: see duels.nullableObject (the repo convention for objects that may be JSON null).
func nullableObject[T any](r huma.Registry) *huma.Schema {
	cp := *huma.SchemaFromType(r, reflect.TypeFor[T]())
	cp.Nullable = true
	return &cp
}

type (
	// SilenceBlockOrNull is a SilenceBlock that may be null.
	SilenceBlockOrNull SilenceBlock
	// ClippingBlockOrNull is a ClippingBlock that may be null.
	ClippingBlockOrNull ClippingBlock
	// TokenLoopsBlockOrNull is a TokenLoopsBlock that may be null.
	TokenLoopsBlockOrNull TokenLoopsBlock
	// StrengthOrNull is a ladder.Strength that may be null.
	StrengthOrNull ladder.Strength
	// TierBModelOrNull is a tierb.Model that may be null.
	TierBModelOrNull tierb.Model
	// TierBASRModelOrNull is a tierb.ASRModel that may be null.
	TierBASRModelOrNull tierb.ASRModel
)

type (
	silenceShape           SilenceBlock
	clippingShape          ClippingBlock
	tokenLoopsShape        TokenLoopsBlock
	strengthShape          ladder.Strength
	tierBModelShape        tierb.Model
	tierBASRModelShape     tierb.ASRModel
	tierBDictionShape      TierBDiction
	tierBAdherenceShape    TierBAdherence
	tierBWorstSectionShape TierBWorstSection
)

// Schema implements huma.SchemaProvider.
func (SilenceBlockOrNull) Schema(r huma.Registry) *huma.Schema {
	return nullableObject[silenceShape](r)
}

// Schema implements huma.SchemaProvider.
func (ClippingBlockOrNull) Schema(r huma.Registry) *huma.Schema {
	return nullableObject[clippingShape](r)
}

// Schema implements huma.SchemaProvider.
func (TokenLoopsBlockOrNull) Schema(r huma.Registry) *huma.Schema {
	return nullableObject[tokenLoopsShape](r)
}

// Schema implements huma.SchemaProvider.
func (StrengthOrNull) Schema(r huma.Registry) *huma.Schema { return nullableObject[strengthShape](r) }

// Schema implements huma.SchemaProvider.
func (TierBModelOrNull) Schema(r huma.Registry) *huma.Schema {
	return nullableObject[tierBModelShape](r)
}

// Schema implements huma.SchemaProvider.
func (TierBASRModelOrNull) Schema(r huma.Registry) *huma.Schema {
	return nullableObject[tierBASRModelShape](r)
}

// Schema implements huma.SchemaProvider: TierB.diction is only ever null or an object.
func (TierBDiction) Schema(r huma.Registry) *huma.Schema {
	return nullableObject[tierBDictionShape](r)
}

// Schema implements huma.SchemaProvider: TierB.adherence is only ever null or an object.
func (TierBAdherence) Schema(r huma.Registry) *huma.Schema {
	return nullableObject[tierBAdherenceShape](r)
}

// Schema implements huma.SchemaProvider: worst_section is only ever null or an object.
func (TierBWorstSection) Schema(r huma.Registry) *huma.Schema {
	return nullableObject[tierBWorstSectionShape](r)
}
