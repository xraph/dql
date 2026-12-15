package qhelp

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/xraph/dql/dsl"
)

// IsNumeric reports whether v is a Go numeric scalar.
func IsNumeric(v any) bool {
	switch v.(type) {
	case float64, float32, int, int64, int32, int16, int8, uint, uint64, uint32, uint16, uint8:
		return true
	default:
		return false
	}
}

// ToFloat converts v to float64, returning 0 when v is non-numeric or unparseable.
func ToFloat(v any) float64 {
	f, _ := ToFloatOk(v)
	return f
}

// ToFloatOk converts v to float64 and reports whether conversion succeeded.
func ToFloatOk(v any) (float64, bool) {
	switch val := v.(type) {
	case float64:
		return val, true
	case float32:
		return float64(val), true
	case int:
		return float64(val), true
	case int64:
		return float64(val), true
	case int32:
		return float64(val), true
	case int16:
		return float64(val), true
	case int8:
		return float64(val), true
	case uint:
		return float64(val), true
	case uint64:
		return float64(val), true
	case uint32:
		return float64(val), true
	case uint16:
		return float64(val), true
	case uint8:
		return float64(val), true
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

// toSignedInt64 extracts an exact signed int64 if v is a signed or small unsigned integer.
func toSignedInt64(v any) (int64, bool) {
	switch val := v.(type) {
	case int:
		return int64(val), true
	case int64:
		return val, true
	case int32:
		return int64(val), true
	case int16:
		return int64(val), true
	case int8:
		return int64(val), true
	case uint:
		if uint64(val) <= math.MaxInt64 {
			return int64(val), true
		}
		return 0, false
	case uint64:
		if val <= math.MaxInt64 {
			return int64(val), true
		}
		return 0, false
	case uint32:
		return int64(val), true
	case uint16:
		return int64(val), true
	case uint8:
		return int64(val), true
	default:
		return 0, false
	}
}

// ToBool coerces a dynamic value to boolean.
func ToBool(v any) bool {
	switch val := v.(type) {
	case bool:
		return val
	case int:
		return val != 0
	case int64:
		return val != 0
	case int32:
		return val != 0
	case float64:
		return val != 0
	case float32:
		return val != 0
	case string:
		return val != "" && val != "false" && val != "0"
	case nil:
		return false
	default:
		return true
	}
}

// FormatScalar formats common scalar types without fmt.Sprintf reflection.
func FormatScalar(v any) string {
	switch val := v.(type) {
	case nil:
		return ""
	case string:
		return val
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case int32:
		return strconv.FormatInt(int64(val), 10)
	case float64:
		return strconv.FormatFloat(val, 'g', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(val), 'g', -1, 32)
	case bool:
		if val {
			return "true"
		}
		return "false"
	case time.Time:
		return val.UTC().Format(time.RFC3339Nano)
	default:
		return fmt.Sprintf("%v", v)
	}
}

// EqualValues compares two scalar values without fmt.Sprintf reflection or
// cross-type stringification collisions.
func EqualValues(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if sa, ok := a.(string); ok {
		if sb, ok := b.(string); ok {
			return sa == sb
		}
		if tb, ok := b.(time.Time); ok {
			if ta, ok := parseRFC3339(sa); ok {
				return ta.Equal(tb)
			}
		}
		return false
	}
	if ba, ok := a.(bool); ok {
		bb, ok := b.(bool)
		return ok && ba == bb
	}
	if IsNumeric(a) && IsNumeric(b) {
		if ia, okA := toSignedInt64(a); okA {
			if ib, okB := toSignedInt64(b); okB {
				return ia == ib
			}
		}
		return ToFloat(a) == ToFloat(b)
	}
	if ta, ok := a.(time.Time); ok {
		if tb, ok := b.(time.Time); ok {
			return ta.Equal(tb)
		}
		if sb, ok := b.(string); ok {
			if tb, ok := parseRFC3339(sb); ok {
				return ta.Equal(tb)
			}
		}
		return false
	}
	return FormatScalar(a) == FormatScalar(b)
}

// CompareValues orders two values (-1, 0, +1) without reflection on fast paths.
func CompareValues(a, b any) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return -1
	}
	if b == nil {
		return 1
	}

	if IsNumeric(a) && IsNumeric(b) {
		if ia, okA := toSignedInt64(a); okA {
			if ib, okB := toSignedInt64(b); okB {
				switch {
				case ia < ib:
					return -1
				case ia > ib:
					return 1
				default:
					return 0
				}
			}
		}
		af, bf := ToFloat(a), ToFloat(b)
		switch {
		case af < bf:
			return -1
		case af > bf:
			return 1
		default:
			return 0
		}
	}

	if ta, okA := asTime(a); okA {
		if tb, okB := asTime(b); okB {
			switch {
			case ta.Before(tb):
				return -1
			case ta.After(tb):
				return 1
			default:
				return 0
			}
		}
	}

	if sa, okA := a.(string); okA {
		if sb, okB := b.(string); okB {
			return strings.Compare(sa, sb)
		}
	}

	if ba, okA := a.(bool); okA {
		if bb, okB := b.(bool); okB {
			switch {
			case ba == bb:
				return 0
			case !ba && bb:
				return -1
			default:
				return 1
			}
		}
	}

	return strings.Compare(FormatScalar(a), FormatScalar(b))
}

func asTime(v any) (time.Time, bool) {
	switch val := v.(type) {
	case time.Time:
		return val, true
	case string:
		return parseRFC3339(val)
	default:
		return time.Time{}, false
	}
}

func parseRFC3339(s string) (time.Time, bool) {
	if len(s) < 20 || s[4] != '-' || s[7] != '-' {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// CanonicalKey produces a collision-free canonical string key for hashing and
// equi-join indexing. Nil, strings, booleans, integers, floats, and timestamps
// receive distinct type tags while integral floats (float64(42.0)) canonicalize
// identically to int/int64(42).
func CanonicalKey(v any) string {
	switch val := v.(type) {
	case nil:
		return "\x01N"
	case string:
		if !strings.HasPrefix(val, "\x01") && !strings.ContainsRune(val, 0) {
			return val
		}
	case bool:
		if val {
			return "\x01T"
		}
		return "\x01F"
	}
	var b strings.Builder
	b.Grow(24)
	appendCanonicalScalar(&b, v)
	return b.String()
}

// GroupKey builds a composite key over cols in row separated by NUL bytes.
// Plain strings without embedded NUL or leading \x01 write verbatim so simple
// string keys retain the compact "a\x00b" representation while nil and typed
// scalars carry unambiguous \x01 tags.
func GroupKey(cols []string, row dsl.Row) string {
	switch len(cols) {
	case 0:
		return ""
	case 1:
		return CanonicalKey(row[cols[0]])
	}
	var b strings.Builder
	b.Grow(len(cols) * 20)
	for i, col := range cols {
		if i > 0 {
			b.WriteByte(0)
		}
		appendCanonicalScalar(&b, row[col])
	}
	return b.String()
}

// FullRowKey produces a deterministic canonical key over every key=value pair
// of row in sorted column order without fmt.Sprintf reflection.
func FullRowKey(row dsl.Row) string {
	if len(row) == 0 {
		return ""
	}
	var stackBuf [16]string
	var cols []string
	if len(row) <= len(stackBuf) {
		cols = stackBuf[:0]
	} else {
		cols = make([]string, 0, len(row))
	}
	for c := range row {
		cols = append(cols, c)
	}
	for i := 1; i < len(cols); i++ {
		for j := i; j > 0 && cols[j-1] > cols[j]; j-- {
			cols[j-1], cols[j] = cols[j], cols[j-1]
		}
	}
	var b strings.Builder
	b.Grow(len(cols) * 16)
	for i, c := range cols {
		if i > 0 {
			b.WriteByte(0)
		}
		b.WriteString(c)
		b.WriteByte('=')
		appendCanonicalScalar(&b, row[c])
	}
	return b.String()
}

func appendCanonicalScalar(b *strings.Builder, v any) {
	switch val := v.(type) {
	case nil:
		b.WriteString("\x01N")
	case string:
		if !strings.HasPrefix(val, "\x01") && !strings.ContainsRune(val, 0) {
			b.WriteString(val)
			return
		}
		b.WriteString("\x01S")
		for i := 0; i < len(val); i++ {
			switch val[i] {
			case 0:
				b.WriteString("\x010")
			case 1:
				b.WriteString("\x011")
			default:
				b.WriteByte(val[i])
			}
		}
	case bool:
		if val {
			b.WriteString("\x01T")
		} else {
			b.WriteString("\x01F")
		}
	case int:
		b.WriteString("\x01I")
		var scratch [20]byte
		b.Write(strconv.AppendInt(scratch[:0], int64(val), 10))
	case int64:
		b.WriteString("\x01I")
		var scratch [20]byte
		b.Write(strconv.AppendInt(scratch[:0], val, 10))
	case int32:
		b.WriteString("\x01I")
		var scratch [20]byte
		b.Write(strconv.AppendInt(scratch[:0], int64(val), 10))
	case int16:
		b.WriteString("\x01I")
		var scratch [20]byte
		b.Write(strconv.AppendInt(scratch[:0], int64(val), 10))
	case int8:
		b.WriteString("\x01I")
		var scratch [20]byte
		b.Write(strconv.AppendInt(scratch[:0], int64(val), 10))
	case uint:
		b.WriteString("\x01I")
		var scratch [20]byte
		b.Write(strconv.AppendUint(scratch[:0], uint64(val), 10))
	case uint64:
		b.WriteString("\x01I")
		var scratch [20]byte
		b.Write(strconv.AppendUint(scratch[:0], val, 10))
	case uint32:
		b.WriteString("\x01I")
		var scratch [20]byte
		b.Write(strconv.AppendUint(scratch[:0], uint64(val), 10))
	case uint16:
		b.WriteString("\x01I")
		var scratch [20]byte
		b.Write(strconv.AppendUint(scratch[:0], uint64(val), 10))
	case uint8:
		b.WriteString("\x01I")
		var scratch [20]byte
		b.Write(strconv.AppendUint(scratch[:0], uint64(val), 10))
	case float64:
		appendCanonicalFloat(b, val)
	case float32:
		appendCanonicalFloat(b, float64(val))
	case time.Time:
		b.WriteString("\x01M")
		var scratch [24]byte
		b.Write(strconv.AppendInt(scratch[:0], val.UTC().UnixNano(), 10))
	default:
		b.WriteString("\x01O")
		fmt.Fprintf(b, "%T:%v", v, v)
	}
}

func appendCanonicalFloat(b *strings.Builder, f float64) {
	if f == 0 {
		b.WriteString("\x01I0")
		return
	}
	if !math.IsNaN(f) && !math.IsInf(f, 0) && f >= -9007199254740992 && f <= 9007199254740992 {
		if i := int64(f); float64(i) == f {
			b.WriteString("\x01I")
			var scratch [20]byte
			b.Write(strconv.AppendInt(scratch[:0], i, 10))
			return
		}
	}
	b.WriteString("\x01D")
	var scratch [32]byte
	b.Write(strconv.AppendFloat(scratch[:0], f, 'g', -1, 64))
}
