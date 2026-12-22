package api

import (
	"slices"

	"github.com/danielgtaylor/huma/v2"
)

// declareNullEnums adds null to the enum of every nullable response field. Huma marks an `enum` pointer field nullable in its type
// alone (`type: ["string","null"], enum: ["a","b"]`), and JSON Schema applies both keywords, so a validator refuses the null the
// server sends. Huma's own request validation accepts null for a nullable field before it reads the enum, so a component a request
// also uses keeps its behaviour.
func declareNullEnums(a huma.API) {
	oapi := a.OpenAPI()
	visited := map[*huma.Schema]bool{}
	for _, item := range oapi.Paths {
		for _, op := range []*huma.Operation{item.Get, item.Put, item.Post, item.Delete, item.Patch} {
			if op == nil {
				continue
			}
			for _, resp := range op.Responses {
				for _, mt := range resp.Content {
					nullEnums(oapi.Components.Schemas, mt.Schema, visited)
				}
			}
		}
	}
}

func nullEnums(reg huma.Registry, s *huma.Schema, visited map[*huma.Schema]bool) {
	r, _ := refTarget(reg, s)
	if r == nil || visited[r] {
		return
	}
	visited[r] = true
	if r.Nullable && len(r.Enum) > 0 && !slices.Contains(r.Enum, nil) {
		r.Enum = append(slices.Clip(r.Enum), nil)
	}
	for _, c := range children(r) {
		nullEnums(reg, c, visited)
	}
	for _, c := range r.Properties {
		nullEnums(reg, c, visited)
	}
	if c, ok := r.AdditionalProperties.(*huma.Schema); ok {
		nullEnums(reg, c, visited)
	}
}
