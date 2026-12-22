package api

import (
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
)

// nullWalk visits the Go type of a response together with its generated schema and records what the schema forbids although
// encoding/json writes it.
type nullWalk struct {
	reg    huma.Registry
	seen   map[reflect.Type]bool
	fields int
	bad    []string
}

func (w *nullWalk) allowsNull(s *huma.Schema) bool {
	s, _ = refTarget(w.reg, s)
	switch {
	case s == nil || len(s.Enum) > 0 && !slices.Contains(s.Enum, nil):
		return false
	case s.Nullable, s.Type == "" && len(children(s)) == 0:
		return true
	}
	return slices.ContainsFunc(append(slices.Clone(s.OneOf), s.AnyOf...), w.allowsNull)
}

// value checks one value of type t at the place called name; canOmit is true when a nil is left out instead of written.
func (w *nullWalk) value(name string, t reflect.Type, canOmit bool, s *huma.Schema) {
	w.fields++
	r, _ := refTarget(w.reg, s)
	if r == nil {
		w.bad = append(w.bad, name+": no schema")
		return
	}
	if r.Nullable && len(r.Enum) > 0 && !slices.Contains(r.Enum, nil) {
		w.bad = append(w.bad, name+": nullable, but its enum does not list null (declareNullEnums)")
	} else if t.Kind() == reflect.Pointer && !canOmit && !w.allowsNull(r) {
		w.bad = append(w.bad, name+": "+t.String()+" is written as null, but the schema forbids null (give the type a nullable schema: see PickViewOrNull)")
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		if r.Properties != nil && !w.seen[t] { // a schema without properties is a type that writes its own JSON
			w.seen[t] = true
			if t.Name() != "" {
				name = t.String()
			}
			w.structFields(name, t, r)
		}
	case reflect.Slice, reflect.Array:
		if r.Items != nil {
			w.value(name+"[]", t.Elem(), false, r.Items)
		}
	case reflect.Map:
		if v, ok := r.AdditionalProperties.(*huma.Schema); ok {
			w.value(name+"{}", t.Elem(), false, v)
		}
	}
}

func (w *nullWalk) structFields(name string, t reflect.Type, s *huma.Schema) {
	for f := range t.Fields() {
		key, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		if f.Anonymous && key == "" {
			e := f.Type
			if e.Kind() == reflect.Pointer {
				e = e.Elem()
			}
			if e.Kind() == reflect.Struct {
				w.structFields(name, e, s)
				continue
			}
		}
		if !f.IsExported() || f.Tag.Get("json") == "-" {
			continue
		}
		if key == "" {
			key = f.Name
		}
		w.value(name+"."+key, f.Type, strings.Contains(opts, "omitempty") || strings.Contains(opts, "omitzero"), s.Properties[key])
	}
}

// TestResponseSchemas_AllowEveryNull: a response field the server can write as null is declared so. Huma declares a pointer to a
// struct as a plain $ref, and a nullable enum without null in its list, and clients that validate the answer then refuse it.
func TestResponseSchemas_AllowEveryNull(t *testing.T) {
	t.Parallel()
	a := New(http.NewServeMux(), Deps{})
	w := &nullWalk{reg: a.OpenAPI().Components.Schemas, seen: map[reflect.Type]bool{}}
	bodies := 0
	for _, item := range a.OpenAPI().Paths {
		for _, op := range []*huma.Operation{item.Get, item.Put, item.Post, item.Delete, item.Patch} {
			if op == nil {
				continue
			}
			for status, resp := range op.Responses {
				mt := resp.Content["application/json"]
				if status[0] != '2' || mt == nil || mt.Schema == nil {
					continue
				}
				if mt.Schema.Ref == "" {
					t.Errorf("%s: the %s body has no component, so its Go type is unknown here", op.OperationID, status)
					continue
				}
				bodies++
				w.value(op.OperationID, w.reg.TypeFromRef(mt.Schema.Ref), false, mt.Schema)
			}
		}
	}
	if bodies < 100 || w.fields < 1000 {
		t.Fatalf("walked %d bodies and %d fields: the check looks at almost nothing", bodies, w.fields)
	}
	slices.Sort(w.bad)
	for _, b := range w.bad {
		t.Error(b)
	}
	t.Logf("%d bodies, %d fields", bodies, w.fields)
}
