package translate

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	python "github.com/tamnd/gopapy/v2/parser2"
)

func (l *lowerer) expression(expr python.Expr, awaited bool) (string, error) {
	switch n := expr.(type) {
	case nil:
		return "nil", nil
	case *python.Constant:
		value, err := l.literal(n)
		if err != nil {
			return "", err
		}
		return "py.Literal(" + goJSON(value) + ")", nil
	case *python.Name:
		if l.locals[n.Id] {
			return fmt.Sprintf("py.Read(vars,%q)", n.Id), nil
		}
		if value, ok := l.constants[n.Id]; ok {
			return "py.Literal(" + goJSON(value) + ")", nil
		}
		return "", l.fail(n, "未解析的名称 %s", n.Id)
	case *python.Attribute:
		if nameOf(n.Value) == "self" {
			if n.Attr == "config" {
				if l.name == "__init__" {
					return "", l.fail(n, "__init__ 运行在配置注入前")
				}
				return "ctx.Config", nil
			}
			if n.Attr == "ctx" || l.methods[n.Attr] != nil {
				return "", l.fail(n, "不支持在值中引用 SDK 上下文或绑定方法")
			}
			return fmt.Sprintf("py.Read(p.state,%q)", n.Attr), nil
		}
		if l.name == "__init__" && strings.HasPrefix(dotted(n), "self.ctx.") {
			return "", l.fail(n, "__init__ 运行在上下文注入前")
		}
		switch dotted(n) {
		case "self.ctx.paths.data_dir":
			return "py.Path{Root:ctx.DataDir,Writable:true}", nil
		case "self.ctx.paths.runtime_dir":
			return "py.Path{Root:ctx.RuntimeDir,Writable:true}", nil
		}
		if l.qualified(n) != "" {
			value, err := l.literal(n)
			if err != nil {
				return "", err
			}
			return "py.Literal(" + goJSON(value) + ")", nil
		}
		left, err := l.expression(n.Value, false)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("py.Attribute(%s,%q)", left, n.Attr), nil
	case *python.Subscript:
		base, err := l.expression(n.Value, false)
		if err != nil {
			return "", err
		}
		if s, ok := n.Slice.(*python.Slice); ok {
			parts, err := l.expressions([]python.Expr{s.Lower, s.Upper, s.Step})
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("py.Slice(%s,%s)", base, strings.Join(parts, ",")), nil
		}
		key, err := l.expression(n.Slice, false)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("py.Index(%s,%s)", base, key), nil
	case *python.Dict:
		keys, err := l.expressions(n.Keys)
		if err != nil {
			return "", err
		}
		values, err := l.expressions(n.Values)
		if err != nil {
			return "", err
		}
		var args []string
		for i, key := range keys {
			if n.Keys[i] == nil {
				return "", l.fail(n, "不支持字典展开")
			}
			args = append(args, key, values[i])
		}
		return "py.Dict(" + strings.Join(args, ",") + ")", nil
	case *python.List:
		return l.sequence(n.Elts, "[]any")
	case *python.Tuple:
		return l.sequence(n.Elts, "py.Tuple")
	case *python.Set:
		return l.sequence(n.Elts, "py.Set")
	case *python.UnaryOp:
		if n.Op != "Not" && n.Op != "UAdd" && n.Op != "USub" {
			return "", l.fail(n, "不支持运算符 %s", n.Op)
		}
		value, err := l.expression(n.Operand, false)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("py.Unary(%q,%s)", n.Op, value), nil
	case *python.BinOp:
		if !binaryOperator(n.Op) {
			return "", l.fail(n, "不支持运算符 %s", n.Op)
		}
		values, err := l.expressions([]python.Expr{n.Left, n.Right})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("py.Binary(%q,%s,%s)", n.Op, values[0], values[1]), nil
	case *python.BoolOp:
		values, err := l.expressions(n.Values)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("py.Boolean(%t,%s)", n.Op == "And", strings.Join(deferred(values), ",")), nil
	case *python.Compare:
		return l.comparison(n)
	case *python.IfExp:
		v, err := l.expressions([]python.Expr{n.Test, n.Body, n.OrElse})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("py.Choose(%s,%s)", v[0], strings.Join(deferred(v[1:]), ",")), nil
	case *python.JoinedStr:
		return l.joinedString(n)
	case *python.Await:
		if !l.async {
			return "", l.fail(n, "await 必须位于 async def")
		}
		if _, ok := n.Value.(*python.Call); !ok {
			return "", l.fail(n, "只支持等待静态调用")
		}
		return l.expression(n.Value, true)
	case *python.Call:
		return l.call(n, awaited)
	}
	return "", l.fail(expr, "不支持表达式 %T", expr)
}

func binaryOperator(op string) bool {
	switch op {
	case "Add", "Sub", "Mult", "Div", "FloorDiv", "Mod":
		return true
	}
	return false
}

func (l *lowerer) expressions(nodes []python.Expr) ([]string, error) {
	values := make([]string, len(nodes))
	for i, node := range nodes {
		value, err := l.expression(node, false)
		if err != nil {
			return nil, err
		}
		values[i] = value
	}
	return values, nil
}

func (l *lowerer) sequence(nodes []python.Expr, kind string) (string, error) {
	items, err := l.expressions(nodes)
	if err != nil {
		return "", err
	}
	return kind + "{" + strings.Join(items, ",") + "}", nil
}

func deferred(values []string) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = "func()any{return " + value + "}"
	}
	return out
}

func (l *lowerer) comparison(node *python.Compare) (string, error) {
	for i, op := range node.Ops {
		switch op {
		case "Eq", "NotEq", "Lt", "LtE", "Gt", "GtE", "In", "NotIn":
		case "Is", "IsNot":
			left := node.Left
			if i > 0 {
				left = node.Comparators[i-1]
			}
			if !identityLiteral(left) && !identityLiteral(node.Comparators[i]) {
				return "", l.fail(node, "is 只支持 None 或布尔常量")
			}
		default:
			return "", l.fail(node, "不支持比较运算 %s", op)
		}
	}
	values, err := l.expressions(append([]python.Expr{node.Left}, node.Comparators...))
	if err != nil {
		return "", err
	}
	ops := make([]string, len(node.Ops))
	for i, op := range node.Ops {
		ops[i] = strconv.Quote(op)
	}
	return fmt.Sprintf("py.Compare([]string{%s},%s)", strings.Join(ops, ","), strings.Join(deferred(values), ",")), nil
}

func identityLiteral(expr python.Expr) bool {
	if n, ok := expr.(*python.Constant); ok {
		return n.Kind == "None" || n.Kind == "True" || n.Kind == "False"
	}
	return false
}

func (l *lowerer) joinedString(node *python.JoinedStr) (string, error) {
	var parts []string
	for _, expr := range node.Values {
		if f, ok := expr.(*python.FormattedValue); ok {
			if f.FormatSpec != nil || (f.Conversion != -1 && f.Conversion != 's' && f.Conversion != 0) {
				return "", l.fail(f, "不支持此 f-string 格式转换")
			}
			expr = f.Value
		}
		value, err := l.expression(expr, false)
		if err != nil {
			return "", err
		}
		parts = append(parts, value)
	}
	return "py.Join(" + strings.Join(parts, ",") + ")", nil
}

func dotted(expr python.Expr) string {
	switch n := expr.(type) {
	case *python.Name:
		return n.Id
	case *python.Attribute:
		if base := dotted(n.Value); base != "" {
			return base + "." + n.Attr
		}
	}
	return ""
}

func (l *lowerer) call(node *python.Call, awaited bool) (string, error) {
	path := dotted(node.Func)
	if strings.HasPrefix(path, "self.ctx.") {
		return l.capability(node, path, awaited)
	}
	if attr, ok := node.Func.(*python.Attribute); ok && nameOf(attr.Value) == "self" {
		if l.name == "__init__" {
			return "", l.fail(node, "构造方法中的实例调用需要独立的初始化阶段")
		}
		m := l.methods[attr.Attr]
		if m == nil || m.name == "__init__" || len(m.args.Args) == 0 || m.async != awaited {
			return "", l.fail(node, "无法静态绑定方法 %s", attr.Attr)
		}
		params := make([]string, 0, len(m.args.Args)-1)
		for _, arg := range m.args.Args[1:] {
			params = append(params, arg.Name)
		}
		args, err := l.bind(node, node.Args, params, m.args.Kwarg != nil)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("py.Must(p.m_%s(ctx,%s))", methodID(m.name), args), nil
	}
	if awaited {
		return "", l.fail(node, "只能 await 已解析的 SDK 调用或插件异步方法")
	}
	if len(node.Keywords) > 0 {
		return "", l.fail(node, "不支持此调用的关键字参数")
	}
	args, err := l.expressions(node.Args)
	if err != nil {
		return "", err
	}
	if l.qualified(node.Func) == "pathlib.Path" {
		if len(args) != 1 {
			return "", l.fail(node, "Path 需要一个 SDK 路径参数")
		}
		return "py.AsPath(" + args[0] + ")", nil
	}
	if name := nameOf(node.Func); name != "" && !l.locals[name] && l.qualified(node.Func) == "" {
		if _, ok := l.constants[name]; !ok {
			arity := map[string][2]int{"str": {0, 1}, "len": {1, 1}, "bool": {0, 1}, "int": {0, 1}, "float": {0, 1}, "range": {1, 3}, "list": {0, 1}, "dict": {0, 1}, "reversed": {1, 1}}
			if limit, ok := arity[name]; ok {
				if len(args) < limit[0] || len(args) > limit[1] {
					return "", l.fail(node, "%s 参数数量错误", name)
				}
				return fmt.Sprintf("py.Builtin(%q,[]any{%s})", name, strings.Join(args, ",")), nil
			}
		}
	}
	if attr, ok := node.Func.(*python.Attribute); ok {
		arity := map[string][2]int{"strip": {0, 1}, "lower": {0, 0}, "upper": {0, 0}, "startswith": {1, 1}, "endswith": {1, 1}, "replace": {2, 3}, "split": {0, 2}, "join": {1, 1}, "get": {1, 2}, "read_text": {0, 1}, "write_text": {1, 2}, "exists": {0, 0}}
		if limit, ok := arity[attr.Attr]; ok {
			if len(args) < limit[0] || len(args) > limit[1] {
				return "", l.fail(node, "%s 参数数量错误", attr.Attr)
			}
			target, err := l.expression(attr.Value, false)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("py.Method(%s,%q,[]any{%s})", target, attr.Attr, strings.Join(args, ",")), nil
		}
	}
	return "", l.fail(node, "无法静态绑定调用 %s", path)
}

func (l *lowerer) bind(node *python.Call, positions []python.Expr, params []string, extra bool) (string, error) {
	if len(positions) > len(params) {
		return "", l.fail(node, "位置参数数量超出签名")
	}
	bound := map[string]bool{}
	var args []string
	for i, expr := range positions {
		v, err := l.expression(expr, false)
		if err != nil {
			return "", err
		}
		name := params[i]
		bound[name] = true
		args = append(args, fmt.Sprintf("%q:%s", name, v))
	}
	for _, kw := range node.Keywords {
		if kw.Arg == "" || bound[kw.Arg] || (!extra && !slices.Contains(params, kw.Arg)) {
			return "", l.fail(kw, "无法静态绑定参数 %s", kw.Arg)
		}
		v, err := l.expression(kw.Value, false)
		if err != nil {
			return "", err
		}
		bound[kw.Arg] = true
		args = append(args, fmt.Sprintf("%q:%s", kw.Arg, v))
	}
	return "map[string]any{" + strings.Join(args, ",") + "}", nil
}

func (l *lowerer) capability(node *python.Call, path string, awaited bool) (string, error) {
	if l.name == "__init__" {
		return "", l.fail(node, "__init__ 运行在上下文注入前")
	}
	if !awaited {
		return "", l.fail(node, "SDK 能力调用需要 await")
	}
	name := strings.TrimPrefix(path, "self.ctx.")
	positions := node.Args
	const raw = "call_capability"
	var params []string
	if name == raw {
		if len(positions) != 1 {
			return "", l.fail(node, "call_capability 需要静态能力名称和具名参数")
		}
		value, err := l.literal(positions[0])
		if err != nil {
			return "", err
		}
		name, _ = value.(string)
		positions = nil
		for _, kw := range node.Keywords {
			if kw.Arg == "timeout_ms" {
				return "", l.fail(kw, "尚不支持覆盖能力调用超时")
			}
		}
	} else {
		signature, ok := sdkCapabilitySignatures[name]
		if !ok {
			return "", l.fail(node, "未映射的 SDK 能力 %s", name)
		}
		params = signature
	}
	if !slices.Contains(l.manifest.Capabilities, name) {
		return "", l.fail(node, "能力 %s 必须在清单中声明", name)
	}
	args, err := l.bind(node, positions, params, true)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("py.Capability(ctx,%q,%s)", name, args), nil
}

var sdkCapabilitySignatures = map[string][]string{
	"send.text":       {"text", "stream_id"},
	"render.html2png": {"html"},
	"llm.generate":    {"prompt"},
	"config.get":      {"key"},
	"config.get_all":  {},
}
