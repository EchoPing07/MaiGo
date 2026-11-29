package translate

import (
	"fmt"
	"strings"

	python "github.com/tamnd/gopapy/v2/parser2"
)

type lowerer struct {
	*compiler
	*unit
	*method
	locals    map[string]bool
	loopDepth int
}

func (c *compiler) emitMethod(out *strings.Builder, u *unit, m *method) error {
	if unsupportedParameters(m.args) || len(m.args.Args) == 0 || m.args.Args[0].Name != "self" {
		return u.fail(m.node, "方法需要 self 和具名参数")
	}
	l := lowerer{compiler: c, unit: u, method: m, locals: map[string]bool{}}
	fmt.Fprintf(out, "func(p *instance)m_%s(ctx *sdk.Context,args map[string]any)(result any,err error){\n", methodID(m.name))
	fmt.Fprintf(out, "defer py.Recover(&err,%q); vars:=map[string]any{}; _=vars\n", u.fail(m.node, m.name).Error())
	parameters := m.args.Args[1:]
	firstDefault := len(parameters) - len(m.args.Defaults)
	parameterNames := make([]string, len(parameters))
	for i, arg := range parameters {
		if l.locals[arg.Name] || arg.Name == "self" {
			return u.fail(arg, "重复方法参数")
		}
		l.locals[arg.Name] = true
		parameterNames[i] = arg.Name
		var preset any
		if i >= firstDefault {
			var err error
			preset, err = u.literal(m.args.Defaults[i-firstDefault])
			if err != nil {
				return err
			}
		}
		typ := u.argumentType(arg.Annotation)
		fmt.Fprintf(out, "vars[%q]=py.Argument(args,%q,py.Literal(%s),%t,%q)\n", arg.Name, arg.Name, goJSON(preset), i < firstDefault, typ)
	}
	if m.args.Kwarg != nil {
		l.locals[m.args.Kwarg.Name] = true
		fmt.Fprintf(out, "vars[%q]=py.Extras(args,py.Literal(%s))\n", m.args.Kwarg.Name, goJSON(parameterNames))
	}
	body := withoutDocstring(m.body)
	collectLocals(l.locals, body)
	if err := l.statements(out, body); err != nil {
		return err
	}
	out.WriteString("return nil,nil}\n")
	return nil
}

func (u *unit) argumentType(annotation python.Expr) string {
	typ, _ := u.configType(annotation)
	return typ
}

func collectLocals(scope map[string]bool, body []python.Stmt) {
	for _, stmt := range body {
		var targets []python.Expr
		switch n := stmt.(type) {
		case *python.Assign:
			targets = n.Targets
		case *python.AnnAssign:
			targets = []python.Expr{n.Target}
		case *python.AugAssign:
			targets = []python.Expr{n.Target}
		case *python.If:
			collectLocals(scope, n.Body)
			collectLocals(scope, n.Orelse)
		case *python.For:
			targets = []python.Expr{n.Target}
			collectLocals(scope, n.Body)
		case *python.While:
			collectLocals(scope, n.Body)
		}
		for _, target := range targets {
			if name := nameOf(target); name != "" {
				scope[name] = true
			}
		}
	}
}

func (l *lowerer) statements(out *strings.Builder, body []python.Stmt) error {
	for _, stmt := range body {
		if err := l.statement(out, stmt); err != nil {
			return err
		}
	}
	return nil
}

func (l *lowerer) statement(out *strings.Builder, stmt python.Stmt) error {
	switch n := stmt.(type) {
	case *python.Pass:
		return nil
	case *python.Return:
		value, err := l.expression(n.Value, false)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "return %s,nil\n", value)
		return nil
	case *python.ExprStmt:
		if l.name == "__init__" && isSuperInit(n.Value) {
			return nil
		}
		value, err := l.expression(n.Value, false)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "_=%s\n", value)
		return nil
	case *python.Assign:
		if len(n.Targets) != 1 {
			return l.fail(n, "只支持单目标赋值")
		}
		return l.assignment(out, n.Targets[0], n.Value, "")
	case *python.AnnAssign:
		if n.Value == nil {
			return l.fail(n, "局部字段需要初始值")
		}
		return l.assignment(out, n.Target, n.Value, "")
	case *python.AugAssign:
		return l.assignment(out, n.Target, n.Value, n.Op)
	case *python.If:
		value, err := l.expression(n.Test, false)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "if py.Truth(%s){\n", value)
		if err := l.statements(out, n.Body); err != nil {
			return err
		}
		if len(n.Orelse) > 0 {
			out.WriteString("}else{\n")
			if err := l.statements(out, n.Orelse); err != nil {
				return err
			}
		}
		out.WriteString("}\n")
		return nil
	case *python.For:
		if len(n.Orelse) > 0 || nameOf(n.Target) == "" || nameOf(n.Target) == "self" {
			return l.fail(n, "for 只支持名称目标，不支持 else")
		}
		value, err := l.expression(n.Iter, false)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "for _,item:=range py.Items(%s){py.CheckContext(ctx);vars[%q]=item\n", value, nameOf(n.Target))
		return l.loop(out, n.Body)
	case *python.While:
		if len(n.Orelse) > 0 {
			return l.fail(n, "while 不支持 else")
		}
		value, err := l.expression(n.Test, false)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "for py.Truth(%s){py.CheckContext(ctx)\n", value)
		return l.loop(out, n.Body)
	case *python.Break, *python.Continue:
		if l.loopDepth == 0 {
			return l.fail(n, "循环控制语句必须位于循环内")
		}
		if _, ok := n.(*python.Break); ok {
			out.WriteString("break\n")
		} else {
			out.WriteString("continue\n")
		}
		return nil
	case *python.Raise:
		call, ok := n.Exc.(*python.Call)
		if !ok || n.Cause != nil || len(call.Args) != 1 || len(call.Keywords) != 0 {
			return l.fail(n, "只支持带消息的内置异常")
		}
		name := nameOf(call.Func)
		switch name {
		case "ValueError", "TypeError", "RuntimeError", "KeyError", "Exception":
		default:
			return l.fail(n, "不支持异常类型 %s", name)
		}
		if l.locals[name] || l.constants[name] != nil {
			return l.fail(n, "异常类型被重新绑定")
		}
		value, err := l.expression(call.Args[0], false)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "return nil,py.Exception(%s)\n", value)
		return nil
	}
	return l.fail(stmt, "不支持语句 %T", stmt)
}

func (l *lowerer) loop(out *strings.Builder, body []python.Stmt) error {
	l.loopDepth++
	err := l.statements(out, body)
	l.loopDepth--
	out.WriteString("}\n")
	return err
}

func (l *lowerer) assignment(out *strings.Builder, target, expr python.Expr, op string) error {
	var base, key string
	switch n := target.(type) {
	case *python.Name:
		if n.Id == "self" {
			return l.fail(target, "不能重新绑定 self")
		}
		base, key = "vars", n.Id
	case *python.Attribute:
		if nameOf(n.Value) != "self" || n.Attr == "ctx" || n.Attr == "config" || l.methods[n.Attr] != nil {
			return l.fail(target, "只支持对实例数据字段赋值")
		}
		base, key = "p.state", n.Attr
	default:
		return l.fail(target, "不支持此赋值目标")
	}
	value, err := l.expression(expr, false)
	if err != nil {
		return err
	}
	if op != "" {
		if !binaryOperator(op) {
			return l.fail(target, "不支持运算符 %s", op)
		}
		value = fmt.Sprintf("py.Binary(%q,py.Read(%s,%q),%s)", op, base, key, value)
	}
	fmt.Fprintf(out, "%s[%q]=%s\n", base, key, value)
	return nil
}

func isSuperInit(expr python.Expr) bool {
	call, ok := expr.(*python.Call)
	if !ok || len(call.Args) != 0 || len(call.Keywords) != 0 {
		return false
	}
	attr, ok := call.Func.(*python.Attribute)
	if !ok || attr.Attr != "__init__" {
		return false
	}
	super, ok := attr.Value.(*python.Call)
	return ok && nameOf(super.Func) == "super" && len(super.Args) == 0 && len(super.Keywords) == 0
}
