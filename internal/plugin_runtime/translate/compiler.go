// Package translate 将可静态解析的 MaiBot SDK 插件编译为 Go SDK 插件。
package translate

import (
	"encoding/json"
	"fmt"
	"go/format"
	"io"
	"io/fs"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	python "github.com/tamnd/gopapy/v2/parser2"
)

type Manifest struct {
	ID, Version, Name, Description, Author string
	Capabilities                           []string
}

type Diagnostic struct {
	File         string
	Line, Column int
	Reason       string
}

func (d *Diagnostic) Error() string {
	return fmt.Sprintf("%s:%d:%d: %s", d.File, d.Line, d.Column, d.Reason)
}

type unit struct {
	file      string
	names     map[string]string
	constants map[string]any
	models    map[string]*model
}

type compiler struct {
	root     fs.FS
	manifest Manifest
	units    map[string]*unit
	methods  map[string]*method
	inputs   map[string][]byte
}

type method struct {
	node       python.Stmt
	name       string
	args       *python.Arguments
	body       []python.Stmt
	decorators []python.Expr
	async      bool
}

const entryFile = "plugin.py"
const maxSourceBytes = 1 << 20

func compile(root fs.FS, manifest Manifest) ([]byte, map[string][]byte, error) {
	c := compiler{root: root, manifest: manifest, units: map[string]*unit{}, methods: map[string]*method{}, inputs: map[string][]byte{}}
	if err := c.checkPackageInit(); err != nil {
		return nil, nil, err
	}
	u, plugin, err := c.parse(entryFile)
	if err != nil {
		return nil, nil, err
	}
	webUI, err := readWebUI(root)
	if err != nil {
		return nil, nil, err
	}
	program, err := c.emit(u, plugin, webUI)
	return program, c.inputs, err
}

func (c *compiler) readSource(file string) ([]byte, error) {
	raw, err := readFile(c.root, file, maxSourceBytes)
	if err == nil {
		c.inputs[file] = raw
	}
	return raw, err
}

func (c *compiler) checkPackageInit() error {
	const file = "__init__.py"
	raw, err := c.readSource(file)
	if err != nil {
		if !isMissing(err) {
			return diagnostic(file, nil, "%v", err)
		}
		return nil
	}
	tree, err := parsePython(file, raw)
	if err != nil {
		return err
	}
	for _, node := range withoutDocstring(tree.Body) {
		if _, ok := node.(*python.Pass); !ok {
			return diagnostic(file, node, "包初始化不支持执行语句")
		}
	}
	return nil
}

func (c *compiler) parse(file string) (*unit, *python.ClassDef, error) {
	if u, ok := c.units[file]; ok {
		if u == nil {
			return nil, nil, diagnostic(file, nil, "循环导入")
		}
		return u, nil, nil
	}
	if len(c.units) >= 64 {
		return nil, nil, diagnostic(file, nil, "包内模块数量超过 64")
	}
	c.units[file] = nil
	raw, err := c.readSource(file)
	if err != nil {
		return nil, nil, diagnostic(file, nil, "读取源码失败: %v", err)
	}
	tree, err := parsePython(file, raw)
	if err != nil {
		return nil, nil, err
	}
	u := &unit{file: file, names: map[string]string{}, constants: map[string]any{}, models: map[string]*model{}}
	var plugin *python.ClassDef
	var factory *method
	for _, stmt := range tree.Body {
		switch s := stmt.(type) {
		case *python.ImportFrom:
			err = c.importFrom(u, s)
		case *python.Import:
			err = u.importPackage(s)
		case *python.ClassDef:
			if len(s.Bases) != 1 || len(s.Keywords) != 0 || len(s.TypeParams) != 0 || len(s.DecoratorList) != 0 {
				err = u.fail(s, "只支持直接继承 MaiBotPlugin 或 PluginConfigBase 的类")
				break
			}
			switch u.qualified(s.Bases[0]) {
			case "maibot_sdk.PluginConfigBase":
				err = u.addModel(s)
			case "maibot_sdk.MaiBotPlugin":
				if file != entryFile || plugin != nil {
					err = u.fail(s, "入口包只能声明一个 MaiBotPlugin")
				} else {
					plugin = s
				}
			default:
				err = u.fail(s, "不支持此继承关系")
			}
		case *python.Assign:
			if len(s.Targets) != 1 {
				err = u.fail(s, "模块常量只接受单一名称")
			} else {
				err = u.defineConstant(s.Targets[0], s.Value)
			}
		case *python.AnnAssign:
			err = u.defineConstant(s.Target, s.Value)
		case *python.FunctionDef:
			if file != entryFile || s.Name != "create_plugin" || factory != nil {
				err = u.fail(s, "模块级函数只支持 create_plugin，辅助函数应声明为插件方法")
			} else {
				factory = asMethod(s)
			}
		case *python.ExprStmt:
			if !isDocstring(s) {
				err = u.fail(s, "不支持模块级执行语句")
			}
		default:
			err = u.fail(stmt, "不支持模块级语句 %T", stmt)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	if file == entryFile {
		if plugin == nil {
			return nil, nil, u.fail(nil, "缺少 MaiBotPlugin 类")
		}
		if err := validateFactory(u, plugin, factory); err != nil {
			return nil, nil, err
		}
	}
	c.units[file] = u
	return u, plugin, nil
}

func parsePython(file string, raw []byte) (*python.Module, error) {
	source := strings.TrimPrefix(string(raw), "\uFEFF")
	source = strings.ReplaceAll(strings.ReplaceAll(source, "\r\n", "\n"), "\r", "\n")
	return python.ParseFile(file, source)
}

var moduleName = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]*$`)

func (c *compiler) importFrom(u *unit, stmt *python.ImportFrom) error {
	switch {
	case stmt.Level == 1 && moduleName.MatchString(stmt.Module):
		target, _, err := c.parse(stmt.Module + ".py")
		if err != nil {
			return err
		}
		for _, name := range stmt.Names {
			key := alias(name)
			if value, ok := target.constants[name.Name]; ok {
				u.constants[key] = value
			} else if m, ok := target.models[name.Name]; ok {
				u.models[key] = m
			} else {
				return u.fail(stmt, "未找到可静态导入的符号 %s.%s", stmt.Module, name.Name)
			}
		}
	case stmt.Level == 0 && supportedImport(stmt.Module):
		for _, name := range stmt.Names {
			if name.Name == "*" {
				return u.fail(stmt, "不支持通配导入")
			}
			if !importSymbolSupported(stmt.Module, name.Name) {
				return u.fail(stmt, "不支持导入 %s.%s", stmt.Module, name.Name)
			}
			u.names[alias(name)] = stmt.Module + "." + name.Name
		}
	default:
		return u.fail(stmt, "没有等价转译实现的依赖: %s%s", strings.Repeat(".", stmt.Level), stmt.Module)
	}
	return nil
}

func (u *unit) importPackage(stmt *python.Import) error {
	for _, n := range stmt.Names {
		if n.Name != "maibot_sdk" && n.Name != "typing" && n.Name != "pathlib" {
			return u.fail(stmt, "没有等价转译实现的依赖: %s", n.Name)
		}
		u.names[alias(n)] = n.Name
	}
	return nil
}

func supportedImport(name string) bool {
	switch name {
	case "maibot_sdk", "maibot_sdk.types", "typing", "pathlib", "__future__":
		return true
	}
	return false
}

func importSymbolSupported(module, name string) bool {
	switch module {
	case "maibot_sdk":
		switch name {
		case "API", "Command", "Tool", "EventHandler", "HookHandler", "HomeCard", "Action", "ReplyExtension",
			"MessageGateway", "MaiBotPlugin", "Field", "PluginConfigBase":
			return true
		}
	case "maibot_sdk.types":
		switch name {
		case "EventType", "ToolParameterInfo", "ToolParamType", "HookMode", "HookOrder", "ErrorPolicy":
			return true
		}
	case "typing":
		switch name {
		case "Any", "Dict", "List", "Tuple", "Optional", "ClassVar", "Literal", "Union", "Mapping":
			return true
		}
	case "pathlib":
		return name == "Path"
	case "__future__":
		return name == "annotations"
	}
	return false
}

func alias(name *python.Alias) string {
	if name.Asname != "" {
		return name.Asname
	}
	return name.Name
}

func (u *unit) qualified(expr python.Expr) string {
	switch e := expr.(type) {
	case *python.Name:
		if _, ok := u.constants[e.Id]; ok {
			return ""
		}
		return u.names[e.Id]
	case *python.Attribute:
		if base := u.qualified(e.Value); base != "" {
			return base + "." + e.Attr
		}
	}
	return ""
}

func (u *unit) defineConstant(target, expr python.Expr) error {
	name, ok := target.(*python.Name)
	if !ok || expr == nil {
		return u.fail(target, "需要静态常量的名称与值")
	}
	value, err := u.literal(expr)
	if err != nil {
		return err
	}
	if _, exists := u.constants[name.Id]; exists {
		return u.fail(target, "重复声明模块常量 %s", name.Id)
	}
	u.constants[name.Id] = value
	return nil
}

func validateFactory(u *unit, plugin *python.ClassDef, factory *method) error {
	if factory == nil {
		return u.fail(plugin, "缺少 create_plugin() 工厂")
	}
	body := withoutDocstring(factory.body)
	if len(body) != 1 || len(factory.args.Args) != 0 || unsupportedParameters(factory.args) || factory.args.Kwarg != nil || len(factory.decorators) != 0 {
		return u.fail(factory.node, "create_plugin() 必须直接返回插件类的实例")
	}
	ret, ok := body[0].(*python.Return)
	if ok {
		call, ok := ret.Value.(*python.Call)
		if ok && nameOf(call.Func) == plugin.Name && len(call.Args) == 0 && len(call.Keywords) == 0 {
			return nil
		}
	}
	return u.fail(factory.node, "create_plugin() 必须直接返回 %s()", plugin.Name)
}

func asMethod(stmt python.Stmt) *method {
	switch s := stmt.(type) {
	case *python.FunctionDef:
		if len(s.TypeParams) == 0 {
			return &method{s, s.Name, s.Args, s.Body, s.DecoratorList, false}
		}
	case *python.AsyncFunctionDef:
		if len(s.TypeParams) == 0 {
			return &method{s, s.Name, s.Args, s.Body, s.DecoratorList, true}
		}
	}
	return nil
}

func unsupportedParameters(args *python.Arguments) bool {
	return len(args.PosOnly) > 0 || len(args.KwOnly) > 0 || args.Vararg != nil
}

func nameOf(expr python.Expr) string {
	if n, ok := expr.(*python.Name); ok {
		return n.Id
	}
	return ""
}

func isDocstring(stmt python.Stmt) bool {
	if e, ok := stmt.(*python.ExprStmt); ok {
		if lit, ok := e.Value.(*python.Constant); ok {
			_, ok := lit.Value.(string)
			return ok
		}
	}
	return false
}

func withoutDocstring(body []python.Stmt) []python.Stmt {
	if len(body) > 0 && isDocstring(body[0]) {
		return body[1:]
	}
	return body
}

func (u *unit) fail(node any, reason string, args ...any) error {
	return diagnostic(u.file, node, reason, args...)
}

func diagnostic(file string, node any, reason string, args ...any) error {
	location := python.Pos{Line: 1}
	value := reflect.ValueOf(node)
	if value.Kind() == reflect.Pointer && !value.IsNil() {
		field := value.Elem().FieldByName("P")
		if field.IsValid() {
			if pos, ok := field.Interface().(python.Pos); ok {
				location = pos
			}
		}
	}
	return &Diagnostic{File: file, Line: max(1, location.Line), Column: max(1, location.Col+1), Reason: fmt.Sprintf(reason, args...)}
}

func readFile(root fs.FS, file string, limit int64) ([]byte, error) {
	f, err := root.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("需要小于 %d 字节的普通文件", limit)
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("文件超过 %d 字节", limit)
	}
	return raw, err
}

func goJSON(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return strconv.Quote(string(raw))
}

func (c *compiler) emit(u *unit, plugin *python.ClassDef, webUI map[string]any) ([]byte, error) {
	var order []*method
	var configModel *model
	for _, stmt := range withoutDocstring(plugin.Body) {
		if m := asMethod(stmt); m != nil {
			if _, exists := c.methods[m.name]; exists {
				return nil, u.fail(stmt, "重复定义方法 %s", m.name)
			}
			c.methods[m.name] = m
			order = append(order, m)
			continue
		}
		var target, value python.Expr
		switch s := stmt.(type) {
		case *python.Assign:
			if len(s.Targets) == 1 {
				target, value = s.Targets[0], s.Value
			}
		case *python.AnnAssign:
			target, value = s.Target, s.Value
		}
		if nameOf(target) != "config_model" || configModel != nil || u.models[nameOf(value)] == nil {
			return nil, u.fail(stmt, "只支持方法和静态 config_model 声明")
		}
		configModel = u.models[nameOf(value)]
	}
	defaults, schema := modelConfig(configModel, c.manifest)
	var out strings.Builder
	out.WriteString("package main\nimport (\"sync\"; \"fmt\"; \"MaiGo/plugins/sdk\"; py \"MaiGo/static/runtime\")\ntype instance struct { mu sync.Mutex; state map[string]any }\n")
	for _, m := range order {
		if err := c.emitMethod(&out, u, m); err != nil {
			return nil, err
		}
	}
	out.WriteString("func main(){ p:=&instance{state:map[string]any{}}; plugin:=sdk.Plugin{Metadata:sdk.Metadata{")
	fmt.Fprintf(&out, "ID:%q,Version:%q,DefaultConfig:py.Object(%s),ConfigSchema:py.Object(%s),WebUI:py.Object(%s),Components:[]sdk.Component{\n", c.manifest.ID, c.manifest.Version, goJSON(defaults), goJSON(schema), goJSON(webUI))
	for _, m := range order {
		if len(m.decorators) == 0 {
			continue
		}
		component, err := u.component(m)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&out, "{Type:%q,Name:%q,Metadata:py.Object(%s),Invoke:func(ctx *sdk.Context,args map[string]any)(any,error){p.mu.Lock();defer p.mu.Unlock();result,err:=p.m_%s(ctx,args);return py.ComponentResult(%q,result,err)}},\n", component.kind, component.name, goJSON(component.meta), methodID(m.name), component.kind)
	}
	out.WriteString("}},")
	if configModel != nil {
		out.WriteString("ValidateConfig:func(config map[string]any)(map[string]any,error){return py.ValidateConfig(config,py.Object(" + goJSON(schema) + "))},")
	}
	for _, life := range []struct{ name, callback, signature, args string }{
		{"__init__", "", "", "nil"},
		{"on_unload", "OnUnload", "ctx *sdk.Context", "nil"},
		{"on_config_update", "OnConfigUpdate", "ctx *sdk.Context, scope string, conf map[string]any, version string", `map[string]any{"scope":scope,"config_data":conf,"version":version}`},
	} {
		m := c.methods[life.name]
		if m == nil {
			continue
		}
		if err := validateLifecycle(u, m); err != nil {
			return nil, err
		}
		if life.callback != "" {
			fmt.Fprintf(&out, "%s:func(%s)error{p.mu.Lock();defer p.mu.Unlock();", life.callback, life.signature)
			if life.name == "on_config_update" {
				out.WriteString("if scope==\"self\"{snapshot:=*ctx;snapshot.Config=conf;ctx=&snapshot};")
			}
			fmt.Fprintf(&out, "_,err:=p.m_%s(ctx,%s);return err},", methodID(m.name), life.args)
		}
	}
	out.WriteString("OnLoad:func(ctx *sdk.Context)error{p.mu.Lock();defer p.mu.Unlock();p.state=map[string]any{};")
	for _, n := range []string{"__init__", "on_load"} {
		if m := c.methods[n]; m != nil {
			if err := validateLifecycle(u, m); err != nil {
				return nil, err
			}
			fmt.Fprintf(&out, "if _,err:=p.m_%s(ctx,nil);err!=nil{return err};", methodID(n))
		}
	}
	out.WriteString("return nil},")
	if webUI != nil {
		out.WriteString("WebUIDocuments:func(ctx *sdk.Context)([]sdk.WebUIDocument,error){return py.Documents(ctx.SourceDir,py.Object(" + goJSON(webUI) + "))},")
	}
	out.WriteString("}; if err:=sdk.Serve(plugin);err!=nil{panic(fmt.Errorf(\"Go 插件启动: %w\",err))}}\n")
	program, err := format.Source([]byte(out.String()))
	if err != nil {
		return nil, u.fail(plugin, "生成 Go 源码失败: %v", err)
	}
	return program, nil
}

func methodID(name string) string {
	return fmt.Sprintf("%x", []byte(name))
}

func validateLifecycle(u *unit, m *method) error {
	expected := []string{"self"}
	if m.name == "on_config_update" {
		expected = append(expected, "scope", "config_data", "version")
	}
	if len(m.decorators) != 0 || len(m.args.Args) != len(expected) || len(m.args.Defaults) > 0 || m.args.Kwarg != nil {
		return u.fail(m.node, "生命周期方法 %s 签名无效", m.name)
	}
	for i, arg := range m.args.Args {
		if arg.Name != expected[i] {
			return u.fail(arg, "生命周期参数应为 %s", expected[i])
		}
	}
	return nil
}
