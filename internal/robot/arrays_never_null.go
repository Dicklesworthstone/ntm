// Package robot provides machine-readable output for AI agents.
// arrays_never_null.go enforces the documented "arrays are never null"
// contract (bd-ws3-contract-breadth-psvyu.2): every slice-typed field in a
// robot envelope must marshal as [] (or be omitted via omitempty), never as
// JSON null. Instead of hand-initializing every constructor, the terminal
// encode paths normalize envelopes through EnsureArraysNeverNull, and a
// registry-walk conformance test (arrays_never_null_conformance_test.go)
// proves the normalizer covers every registered envelope type.
package robot

import (
	"encoding/json"
	"reflect"
)

var jsonMarshalerType = reflect.TypeOf((*json.Marshaler)(nil)).Elem()

// EnsureArraysNeverNull walks v (which should be a pointer to a robot
// envelope) and replaces every reachable nil slice with an empty, non-nil
// slice so it marshals as [] instead of null.
//
// Rules:
//   - []byte (and other byte slices) are skipped: they marshal as base64
//     strings, not JSON arrays, and types like json.RawMessage break when
//     forced to a non-nil empty value.
//   - Values whose types implement json.Marshaler are left alone; their
//     marshaler owns the representation.
//   - Unexported fields are skipped (encoding/json ignores them anyway).
//   - Map values and interface contents are normalized via copy-and-set
//     because they are not addressable in place.
func EnsureArraysNeverNull(v interface{}) {
	if v == nil {
		return
	}
	visited := make(map[normalizeVisitKey]bool)
	ensureValue(reflect.ValueOf(v), visited)
}

// NormalizeArraysNeverNull applies the arrays-never-null contract and returns
// the value to encode. Pointer payloads are normalized in place (and returned
// unchanged); value payloads — which EnsureArraysNeverNull cannot mutate
// because they are unaddressable — are copied into an addressable temporary,
// normalized there, and the normalized copy is returned. Terminal encode
// paths must encode the RETURN value, not the argument.
func NormalizeArraysNeverNull(v interface{}) interface{} {
	if v == nil {
		return v
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Ptr || rv.Kind() == reflect.Map {
		EnsureArraysNeverNull(v)
		return v
	}
	copied := reflect.New(rv.Type())
	copied.Elem().Set(rv)
	if elem := copied.Elem(); elem.Kind() == reflect.Slice && elem.IsNil() && !isByteSlice(elem.Type()) && !implementsJSONMarshaler(elem) {
		elem.Set(reflect.MakeSlice(elem.Type(), 0, 0))
	}
	EnsureArraysNeverNull(copied.Interface())
	return copied.Elem().Interface()
}

type normalizeVisitKey struct {
	ptr uintptr
	len int // populated only for non-empty slices to distinguish s and s[:1]
	typ reflect.Type
}

func implementsJSONMarshaler(v reflect.Value) bool {
	if !v.IsValid() {
		return false
	}
	t := v.Type()
	if t == nil || t.Kind() == reflect.Interface {
		return false
	}
	if t.Implements(jsonMarshalerType) {
		return true
	}
	return v.CanAddr() && t.Kind() != reflect.Ptr && reflect.PointerTo(t).Implements(jsonMarshalerType)
}

// NormalizeArraysNeverNullCopy returns a value whose reachable nil non-byte
// slices are replaced with empty slices without mutating caller-owned pointers,
// slices, arrays, or maps. Safe for concurrent HTTP response writers sharing
// immutable or shallow-cloned structs/maps across goroutines.
func NormalizeArraysNeverNullCopy(v interface{}) interface{} {
	if v == nil {
		return nil
	}
	active := make(map[normalizeVisitKey]bool)
	normalized, changed := normalizeValueCopy(reflect.ValueOf(v), active, 0)
	if !changed {
		return v
	}
	if !normalized.IsValid() {
		return nil
	}
	return normalized.Interface()
}

const maxNormalizeCopyDepth = 64

func normalizeValueCopy(v reflect.Value, active map[normalizeVisitKey]bool, depth int) (reflect.Value, bool) {
	if !v.IsValid() || depth > maxNormalizeCopyDepth {
		return v, false
	}
	t := v.Type()
	if implementsJSONMarshaler(v) {
		return v, false
	}

	switch v.Kind() {
	case reflect.Ptr:
		if v.IsNil() {
			return v, false
		}
		key := normalizeVisitKey{ptr: v.Pointer(), typ: t}
		if active[key] {
			return v, false
		}
		active[key] = true
		elem, changed := normalizeValueCopy(v.Elem(), active, depth+1)
		delete(active, key)
		if !changed {
			return v, false
		}
		cp := reflect.New(t.Elem())
		cp.Elem().Set(elem)
		return cp, true

	case reflect.Interface:
		if v.IsNil() {
			return v, false
		}
		elem, changed := normalizeValueCopy(v.Elem(), active, depth+1)
		if !changed {
			return v, false
		}
		return elem, true

	case reflect.Struct:
		var cp reflect.Value
		changed := false
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if field.PkgPath != "" {
				continue
			}
			if field.Tag.Get("json") == "-" && !field.Anonymous {
				continue
			}
			fv := v.Field(i)
			normField, fieldChanged := normalizeValueCopy(fv, active, depth+1)
			if !fieldChanged {
				continue
			}
			if !changed {
				cp = reflect.New(t).Elem()
				cp.Set(v)
				changed = true
			}
			cp.Field(i).Set(normField)
		}
		if !changed {
			return v, false
		}
		return cp, true

	case reflect.Slice:
		if isByteSlice(t) {
			return v, false
		}
		if v.IsNil() {
			return reflect.MakeSlice(t, 0, 0), true
		}
		if v.Len() == 0 {
			return v, false
		}
		key := normalizeVisitKey{ptr: v.Pointer(), len: v.Len(), typ: t}
		if active[key] {
			return v, false
		}
		active[key] = true
		var cp reflect.Value
		changed := false
		for i := 0; i < v.Len(); i++ {
			normElem, elemChanged := normalizeValueCopy(v.Index(i), active, depth+1)
			if !elemChanged {
				continue
			}
			if !changed {
				cp = reflect.MakeSlice(t, v.Len(), v.Len())
				reflect.Copy(cp, v)
				changed = true
			}
			cp.Index(i).Set(normElem)
		}
		delete(active, key)
		if !changed {
			return v, false
		}
		return cp, true

	case reflect.Array:
		var cp reflect.Value
		changed := false
		for i := 0; i < v.Len(); i++ {
			normElem, elemChanged := normalizeValueCopy(v.Index(i), active, depth+1)
			if !elemChanged {
				continue
			}
			if !changed {
				cp = reflect.New(t).Elem()
				cp.Set(v)
				changed = true
			}
			cp.Index(i).Set(normElem)
		}
		if !changed {
			return v, false
		}
		return cp, true

	case reflect.Map:
		if v.IsNil() {
			return v, false
		}
		key := normalizeVisitKey{ptr: v.Pointer(), typ: t}
		if active[key] {
			return v, false
		}
		active[key] = true
		var keys []reflect.Value
		var vals []reflect.Value
		iter := v.MapRange()
		for iter.Next() {
			mv := iter.Value()
			normVal, valChanged := normalizeValueCopy(mv, active, depth+1)
			if !valChanged {
				continue
			}
			keys = append(keys, iter.Key())
			vals = append(vals, normVal)
		}
		delete(active, key)
		if len(keys) == 0 {
			return v, false
		}
		cp := reflect.MakeMapWithSize(t, v.Len())
		copyIter := v.MapRange()
		for copyIter.Next() {
			cp.SetMapIndex(copyIter.Key(), copyIter.Value())
		}
		for i := range keys {
			val := vals[i]
			if !val.IsValid() {
				val = reflect.Zero(t.Elem())
			}
			cp.SetMapIndex(keys[i], val)
		}
		return cp, true
	}

	return v, false
}

func ensureValue(v reflect.Value, visited map[normalizeVisitKey]bool) {
	if !v.IsValid() {
		return
	}
	t := v.Type()
	// Custom marshalers own their JSON representation.
	if implementsJSONMarshaler(v) {
		return
	}

	switch v.Kind() {
	case reflect.Ptr:
		if v.IsNil() {
			return
		}
		key := normalizeVisitKey{ptr: v.Pointer(), typ: t}
		if visited[key] {
			return
		}
		visited[key] = true
		ensureValue(v.Elem(), visited)

	case reflect.Interface:
		if v.IsNil() {
			return
		}
		elem := v.Elem()
		if elem.Kind() == reflect.Ptr || elem.Kind() == reflect.Map {
			// Pointer/map contents are shared; normalize through them.
			ensureValue(elem, visited)
			return
		}
		if !v.CanSet() {
			return
		}
		// Value payloads (structs, slices) must be copied, normalized,
		// and stored back.
		copied := reflect.New(elem.Type()).Elem()
		copied.Set(elem)
		ensureValue(copied, visited)
		if copied.Kind() == reflect.Slice && copied.IsNil() && !isByteSlice(copied.Type()) && !implementsJSONMarshaler(copied) {
			copied.Set(reflect.MakeSlice(copied.Type(), 0, 0))
		}
		v.Set(copied)

	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if field.PkgPath != "" { // unexported
				continue
			}
			if field.Tag.Get("json") == "-" && !field.Anonymous {
				continue
			}
			fv := v.Field(i)
			if fv.Kind() == reflect.Slice && fv.CanSet() && fv.IsNil() && !isByteSlice(fv.Type()) && !implementsJSONMarshaler(fv) {
				fv.Set(reflect.MakeSlice(fv.Type(), 0, 0))
				continue
			}
			ensureValue(fv, visited)
		}

	case reflect.Slice:
		if v.IsNil() || isByteSlice(t) || v.Len() == 0 {
			return
		}
		key := normalizeVisitKey{ptr: v.Pointer(), len: v.Len(), typ: t}
		if visited[key] {
			return
		}
		visited[key] = true
		for i := 0; i < v.Len(); i++ {
			elem := v.Index(i)
			if elem.Kind() == reflect.Slice && elem.CanSet() && elem.IsNil() && !isByteSlice(elem.Type()) && !implementsJSONMarshaler(elem) {
				elem.Set(reflect.MakeSlice(elem.Type(), 0, 0))
				continue
			}
			ensureValue(elem, visited)
		}

	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			ensureValue(v.Index(i), visited)
		}

	case reflect.Map:
		if v.IsNil() {
			return
		}
		key := normalizeVisitKey{ptr: v.Pointer(), typ: t}
		if visited[key] {
			return
		}
		visited[key] = true
		iter := v.MapRange()
		for iter.Next() {
			mv := iter.Value()
			switch mv.Kind() {
			case reflect.Ptr, reflect.Map:
				ensureValue(mv, visited)
			case reflect.Struct, reflect.Slice, reflect.Interface, reflect.Array:
				copied := reflect.New(mv.Type()).Elem()
				copied.Set(mv)
				if copied.Kind() == reflect.Slice && copied.IsNil() && !isByteSlice(copied.Type()) && !implementsJSONMarshaler(copied) {
					copied.Set(reflect.MakeSlice(copied.Type(), 0, 0))
				} else {
					ensureValue(copied, visited)
				}
				v.SetMapIndex(iter.Key(), copied)
			}
		}
	}
}

func isByteSlice(t reflect.Type) bool {
	return t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8
}
