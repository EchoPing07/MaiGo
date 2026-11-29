// Package runtime 提供生成代码用到的 Python 值语义及 SDK 映射。
package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"
)

type Tuple []any
type Set []any

func (Set) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("set 无法序列化为插件响应")
}

func Recover(err *error, location string) {
	if failed := recover(); failed != nil {
		*err = fmt.Errorf("%s: %v", location, failed)
	}
}

func Must(value any, err error) any {
	if err != nil {
		panic(err)
	}
	return value
}

func Exception(message any) error { return fmt.Errorf("%s", text(message)) }

func CheckContext(ctx context.Context) {
	if err := ctx.Err(); err != nil {
		panic(err)
	}
}

func Literal(raw string) any {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		panic(err)
	}
	return normalize(value)
}

func Object(raw string) map[string]any {
	value, _ := Literal(raw).(map[string]any)
	return value
}

func normalize(value any) any {
	switch v := value.(type) {
	case json.Number:
		if x, err := v.Int64(); err == nil {
			return x
		}
		if x, err := v.Float64(); err == nil {
			return x
		}
		panic(fmt.Errorf("不支持数字 %s", v))
	case []any:
		for i, item := range v {
			v[i] = normalize(item)
		}
	case map[string]any:
		for key, item := range v {
			v[key] = normalize(item)
		}
	}
	return value
}

func Read(values map[string]any, key string) any {
	if value, ok := values[key]; ok {
		return value
	}
	panic(fmt.Errorf("名称或字段未赋值: %s", key))
}

func Attribute(value any, name string) any { return Read(object(value), name) }

func Argument(args map[string]any, name string, fallback any, required bool, typ string) any {
	value, exists := args[name]
	if !exists {
		if required {
			panic(fmt.Errorf("缺少参数 %s", name))
		}
		value = fallback
	}
	if typ != "" && !hasType(value, typ) {
		panic(fmt.Errorf("参数 %s 需要 %s", name, typ))
	}
	return value
}

func Extras(args map[string]any, names any) map[string]any {
	exclude := map[string]bool{}
	for _, n := range Items(names) {
		exclude[str(n)] = true
	}
	out := map[string]any{}
	for key, v := range args {
		if !exclude[key] {
			out[key] = v
		}
	}
	return out
}

func Dict(items ...any) map[string]any {
	out := make(map[string]any, len(items)/2)
	for i := 0; i < len(items); i += 2 {
		out[str(items[i])] = items[i+1]
	}
	return out
}

func Index(value, key any) any {
	switch v := value.(type) {
	case map[string]any:
		return Read(v, str(key))
	case []any:
		return v[index(key, len(v))]
	case Tuple:
		return v[index(key, len(v))]
	case string:
		runes := []rune(v)
		return string(runes[index(key, len(runes))])
	}
	panic(fmt.Errorf("无法对 %T 取下标", value))
}

func index(value any, length int) int {
	i := integer(value)
	if i < 0 {
		i += int64(length)
	}
	if i < 0 || i >= int64(length) {
		panic(fmt.Errorf("下标越界"))
	}
	return int(i)
}

func Slice(value, lower, upper, step any) any {
	if step != nil && integer(step) != 1 {
		panic(fmt.Errorf("只支持步长为 1 的切片"))
	}
	switch v := value.(type) {
	case []any:
		a, b := bounds(len(v), lower, upper)
		return append([]any{}, v[a:b]...)
	case Tuple:
		a, b := bounds(len(v), lower, upper)
		return append(Tuple{}, v[a:b]...)
	case string:
		runes := []rune(v)
		a, b := bounds(len(runes), lower, upper)
		return string(runes[a:b])
	}
	panic(fmt.Errorf("无法对 %T 切片", value))
}

func bounds(length int, lower, upper any) (int, int) {
	limit := int64(length)
	bound := func(value any, fallback int64) int64 {
		if value == nil {
			return fallback
		}
		x := integer(value)
		if x < 0 {
			x += limit
		}
		return min(max(0, x), limit)
	}
	start := bound(lower, 0)
	return int(start), int(max(start, bound(upper, limit)))
}

func Truth(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case int64:
		return v != 0
	case float64:
		return v != 0
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case Tuple:
		return len(v) > 0
	case Set:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	default:
		return true
	}
}

func Boolean(and bool, values ...func() any) any {
	var last any
	for _, get := range values {
		last = get()
		if Truth(last) != and {
			break
		}
	}
	return last
}

func Choose(cond any, on, off func() any) any {
	if Truth(cond) {
		return on()
	}
	return off()
}

func Compare(ops []string, values ...func() any) bool {
	left := values[0]()
	for i, op := range ops {
		right := values[i+1]()
		if !compare(op, left, right) {
			return false
		}
		left = right
	}
	return true
}

func compare(op string, a, b any) bool {
	switch op {
	case "Eq", "NotEq":
		return equal(a, b) == (op == "Eq")
	case "Is", "IsNot":
		return reflect.DeepEqual(a, b) == (op == "Is")
	case "In", "NotIn":
		return contains(b, a) == (op == "In")
	}
	var c int
	if left, ok := a.(string); ok {
		c = strings.Compare(left, str(b))
	} else {
		c = rational(a).Cmp(rational(b))
	}
	switch op {
	case "Lt":
		return c < 0
	case "LtE":
		return c <= 0
	case "Gt":
		return c > 0
	case "GtE":
		return c >= 0
	}
	panic(fmt.Errorf("未知比较 %s", op))
}

func equal(a, b any) bool {
	if isNumber(a) && isNumber(b) {
		return rational(a).Cmp(rational(b)) == 0
	}
	switch a := a.(type) {
	case []any:
		other, ok := b.([]any)
		return ok && equalLists(a, other)
	case Tuple:
		other, ok := b.(Tuple)
		return ok && equalLists(a, other)
	case map[string]any:
		other, ok := b.(map[string]any)
		if !ok || len(a) != len(other) {
			return false
		}
		for key, value := range a {
			if item, ok := other[key]; !ok || !equal(value, item) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(a, b)
}

func equalLists(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i, v := range a {
		if !equal(v, b[i]) {
			return false
		}
	}
	return true
}

func contains(container, value any) bool {
	switch c := container.(type) {
	case string:
		return strings.Contains(c, str(value))
	case map[string]any:
		_, exists := c[str(value)]
		return exists
	case Set:
		for _, v := range c {
			if equal(v, value) {
				return true
			}
		}
		return false
	}
	for _, item := range Items(container) {
		if equal(item, value) {
			return true
		}
	}
	return false
}

func Items(value any) []any {
	switch v := value.(type) {
	case []any:
		return v
	case Tuple:
		return v
	case string:
		items := []any{}
		for _, r := range v {
			items = append(items, string(r))
		}
		return items
	}
	panic(fmt.Errorf("不支持迭代 %T", value))
}

func Unary(op string, value any) any {
	switch op {
	case "Not":
		return !Truth(value)
	case "UAdd":
		return Binary("Add", int64(0), value)
	case "USub":
		return Binary("Sub", int64(0), value)
	}
	panic(fmt.Errorf("未知一元运算 %s", op))
}

func Binary(op string, a, b any) any {
	if path, ok := a.(Path); ok && op == "Div" {
		return path.join(b)
	}
	switch a := a.(type) {
	case string:
		if op == "Add" {
			return a + str(b)
		}
		if op == "Mult" {
			return strings.Repeat(a, repetitions(b, len(a)))
		}
	case []any:
		if op == "Add" {
			return append(append([]any{}, a...), list(b)...)
		}
		if op == "Mult" {
			out := make([]any, 0)
			for range repetitions(b, len(a)) {
				out = append(out, a...)
			}
			return out
		}
	}
	if ai, ok := asInteger(a); ok && op != "Div" {
		if bi, ok := asInteger(b); ok {
			return integerBinary(op, ai, bi)
		}
	}
	x, y := number(a), number(b)
	if (op == "Div" || op == "FloorDiv" || op == "Mod") && y == 0 {
		panic(fmt.Errorf("除数为零"))
	}
	switch op {
	case "Add":
		return x + y
	case "Sub":
		return x - y
	case "Mult":
		return x * y
	case "Div":
		return x / y
	case "FloorDiv":
		return math.Floor(x / y)
	case "Mod":
		return x - math.Floor(x/y)*y
	}
	panic(fmt.Errorf("未知二元运算 %s", op))
}

func integerBinary(op string, a, b int64) any {
	x, y := big.NewInt(a), big.NewInt(b)
	switch op {
	case "Add":
		x.Add(x, y)
	case "Sub":
		x.Sub(x, y)
	case "Mult":
		x.Mul(x, y)
	case "FloorDiv", "Mod":
		if b == 0 {
			panic(fmt.Errorf("除数为零"))
		}
		remainder := new(big.Int)
		x.QuoRem(x, y, remainder)
		if remainder.Sign() != 0 && remainder.Sign() != y.Sign() {
			x.Sub(x, big.NewInt(1))
			remainder.Add(remainder, y)
		}
		if op == "Mod" {
			x = remainder
		}
	default:
		panic(fmt.Errorf("未知整数运算 %s", op))
	}
	if !x.IsInt64() {
		panic(fmt.Errorf("整数溢出 64 位范围"))
	}
	return x.Int64()
}

func repetitions(value any, size int) int {
	count := max(0, integer(value))
	if size > 0 && count > int64((16<<20)/size) {
		panic(fmt.Errorf("序列重复结果过大"))
	}
	if size == 0 {
		return 0
	}
	return int(count)
}

func asInteger(value any) (int64, bool) {
	switch v := value.(type) {
	case int64:
		return v, true
	case bool:
		if v {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

func integer(value any) int64 {
	if x, ok := asInteger(value); ok {
		return x
	}
	panic(fmt.Errorf("需要整数，实际是 %T", value))
}

func isNumber(value any) bool {
	if _, ok := asInteger(value); ok {
		return true
	}
	_, ok := value.(float64)
	return ok
}

func number(value any) float64 {
	if x, ok := asInteger(value); ok {
		return float64(x)
	}
	if x, ok := value.(float64); ok {
		return x
	}
	panic(fmt.Errorf("需要数值，实际是 %T", value))
}

func rational(value any) *big.Rat {
	if x, ok := asInteger(value); ok {
		return new(big.Rat).SetInt64(x)
	}
	r := new(big.Rat).SetFloat64(number(value))
	if r == nil {
		panic(fmt.Errorf("仅支持有限数值"))
	}
	return r
}

func str(value any) string {
	if v, ok := value.(string); ok {
		return v
	}
	panic(fmt.Errorf("需要字符串，实际是 %T", value))
}

func text(value any) string {
	switch v := value.(type) {
	case nil:
		return "None"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case string:
		return v
	case float64:
		raw := strconv.FormatFloat(v, 'g', -1, 64)
		if !strings.ContainsAny(raw, ".eE") {
			raw += ".0"
		}
		return raw
	case int64:
		return strconv.FormatInt(v, 10)
	case Path:
		return v.name()
	}
	panic(fmt.Errorf("不支持 %T 的字符串转换", value))
}

func Join(values ...any) string {
	var output strings.Builder
	for _, v := range values {
		output.WriteString(text(v))
	}
	return output.String()
}

func length(value any) int64 {
	switch v := value.(type) {
	case string:
		return int64(utf8.RuneCountInString(v))
	case []any:
		return int64(len(v))
	case Tuple:
		return int64(len(v))
	case Set:
		return int64(len(v))
	case map[string]any:
		return int64(len(v))
	}
	panic(fmt.Errorf("无法获取 %T 的长度", value))
}

func object(value any) map[string]any {
	if v, ok := value.(map[string]any); ok {
		return v
	}
	panic(fmt.Errorf("需要字典，实际是 %T", value))
}

func list(value any) []any {
	if v, ok := value.([]any); ok {
		return v
	}
	panic(fmt.Errorf("需要列表，实际是 %T", value))
}
