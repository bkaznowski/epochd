package sharedclock

import (
	"reflect"
	"strings"
	"testing"
)

// level is a test, or what go test puts around all top-level tests.
type level struct {
	id   any // equal for the same test
	name string
}

// lineage returns a test, the test it is in, the one that is in, and so on. It returns nil if
// it cannot tell, such as for a testing.TB that is not go test's own.
//
// It reads fields that the testing package does not export, because the names are not enough:
// t.Run("a/b") in a test makes the same name as t.Run("b") in its subtest "a". Nothing writes
// them once a test has started.
func lineage(tb testing.TB) (levels []level) {
	switch tb.(type) {
	case *testing.T, *testing.B, *testing.F:
	default:
		return nil
	}
	v := reflect.ValueOf(tb)
	if v.IsNil() {
		return nil
	}
	for v = v.Elem().FieldByName("common"); ; v = v.FieldByName("parent").Elem() {
		if v.Kind() != reflect.Struct {
			return nil
		}
		name, parent := v.FieldByName("name"), v.FieldByName("parent")
		if name.Kind() != reflect.String || parent.Kind() != reflect.Pointer {
			return nil // another version of Go
		}
		levels = append(levels, level{v.Addr().Pointer(), name.String()})
		if parent.IsNil() {
			break
		}
	}
	if len(levels) < 2 {
		return nil
	}
	return levels
}

// lineageByName is lineage as far as a name tells: each slash may also be part of a name.
func lineageByName(name string) (levels []level) {
	for name != "" {
		levels = append(levels, level{name, name})
		name = name[:max(strings.LastIndex(name, "/"), 0)]
	}
	return append(levels, level{"", ""})
}

func indexOf(levels []level, id any) int {
	for i, l := range levels {
		if l.id == id {
			return i
		}
	}
	return -1
}

// isAround reports whether other is a subtest of t, at any depth. It is a guess if one of
// them is not go test's own.
func (t *Test) isAround(other *Test) bool {
	outer, inner := lineage(t.tb), lineage(other.tb)
	if outer == nil || inner == nil {
		outer, inner = lineageByName(t.tb.Name()), lineageByName(other.tb.Name())
	}
	return indexOf(inner, outer[0].id) > 0
}
