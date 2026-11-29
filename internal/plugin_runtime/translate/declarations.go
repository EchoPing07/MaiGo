package translate

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"math"
	"strings"

	python "github.com/tamnd/gopapy/v2/parser2"
)

func (u *unit) literal(node python.Expr) (any, error) {
	switch n := node.(type) {
	case *python.Constant:
		switch n.Kind {
		case "True":
			return true, nil
		case "False":
			return false, nil
		case "None":
			return nil, nil
		case "Ellipsis":
			return nil, u.fail(n, "不支持 Ellipsis")
		}
		switch v := n.Value.(type) {
		case bool, string, int, int64:
			return v, nil
		case float64:
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				return v, nil
			}
		}
	case *python.Name:
		if value, ok := u.constants[n.Id]; ok {
			return value, nil
		}
	case *python.Attribute:
		parts := strings.Split(u.qualified(n), ".")
		if len(parts) == 4 && parts[0] == "maibot_sdk" && parts[1] == "types" {
			switch parts[2] {
			case "EventType", "ToolParamType", "HookMode", "HookOrder", "ErrorPolicy":
				return strings.ToLower(parts[3]), nil
			}
		}
	case *python.UnaryOp:
		if n.Op == "USub" || n.Op == "UAdd" {
			value, err := u.literal(n.Operand)
			if err != nil {
				return nil, err
			}
			if n.Op == "UAdd" {
				return value, nil
			}
			switch num := value.(type) {
			case int:
				return -num, nil
			case int64:
				return -num, nil
			case float64:
				return -num, nil
			}
		}
	case *python.List:
		return u.literalList(n.Elts)
	case *python.Tuple:
		return u.literalList(n.Elts)
	case *python.Dict:
		out := map[string]any{}
		for i, k := range n.Keys {
			key, err := u.literal(k)
			if err != nil {
				return nil, err
			}
			s, ok := key.(string)
			if !ok {
				return nil, u.fail(k, "静态字典键必须是字符串")
			}
			item, err := u.literal(n.Values[i])
			if err != nil {
				return nil, err
			}
			out[s] = item
		}
		return out, nil
	case *python.Call:
		if u.qualified(n.Func) == "maibot_sdk.types.ToolParameterInfo" && len(n.Args) == 0 {
			return u.keywords(n)
		}
	}
	return nil, u.fail(node, "需要静态字面量或已声明的常量")
}

func (u *unit) literalList(nodes []python.Expr) ([]any, error) {
	result := make([]any, 0, len(nodes))
	for _, node := range nodes {
		value, err := u.literal(node)
		if err != nil {
			return nil, err
		}
		result = append(result, value)
	}
	return result, nil
}

func (u *unit) keywords(call *python.Call) (map[string]any, error) {
	attrs := map[string]any{}
	for _, kw := range call.Keywords {
		if kw.Arg == "" {
			return nil, u.fail(kw, "静态声明不支持关键字展开")
		}
		if _, ok := attrs[kw.Arg]; ok {
			return nil, u.fail(kw, "重复参数 %s", kw.Arg)
		}
		value, err := u.literal(kw.Value)
		if err != nil {
			return nil, err
		}
		attrs[kw.Arg] = value
	}
	return attrs, nil
}

type component struct {
	kind, name string
	meta       map[string]any
}

var componentKinds = map[string]string{
	"API": "API", "Command": "COMMAND", "Tool": "TOOL", "EventHandler": "EVENT_HANDLER",
	"HookHandler": "HOOK_HANDLER", "HomeCard": "HOME_CARD", "Action": "ACTION",
	"MessageGateway": "MESSAGE_GATEWAY", "ReplyExtension": "REPLY_EXTENSION",
}

func (u *unit) component(m *method) (component, error) {
	if len(m.decorators) != 1 {
		return component{}, u.fail(m.node, "方法需要单一 SDK 组件装饰器")
	}
	call, ok := m.decorators[0].(*python.Call)
	if !ok {
		return component{}, u.fail(m.decorators[0], "需要调用形式的 SDK 装饰器")
	}
	kind := componentKinds[strings.TrimPrefix(u.qualified(call.Func), "maibot_sdk.")]
	if kind == "" || len(call.Args) > 1 {
		return component{}, u.fail(call, "不支持此 SDK 装饰器调用")
	}
	meta, err := u.keywords(call)
	if err != nil {
		return component{}, err
	}
	nameKey := "name"
	if kind == "HOOK_HANDLER" {
		nameKey = "hook"
	}
	if len(call.Args) == 1 {
		if _, duplicate := meta[nameKey]; duplicate {
			return component{}, u.fail(call, "重复设置 %s", nameKey)
		}
		meta[nameKey], err = u.literal(call.Args[0])
		if err != nil {
			return component{}, err
		}
	}
	name, _ := meta["name"].(string)
	delete(meta, "name")
	if kind == "HOOK_HANDLER" && name == "" {
		name = m.name
	}
	if strings.TrimSpace(name) == "" {
		return component{}, u.fail(call, "组件名称不能为空")
	}
	switch kind {
	case "API":
		if meta["version"] == nil || meta["version"] == "" {
			meta["version"] = "1"
		}
		if meta["public"] == nil {
			meta["public"] = false
		}
	case "COMMAND":
		if value, ok := meta["pattern"]; ok {
			meta["command_pattern"] = value
			delete(meta, "pattern")
		}
	case "TOOL":
		if raw, ok := meta["parameters"].(map[string]any); ok {
			meta["parameters_raw"] = raw
			delete(meta, "parameters")
		}
	case "EVENT_HANDLER":
		if meta["event_type"] == nil {
			meta["event_type"] = "on_message"
		}
	case "HOOK_HANDLER":
		if hook, _ := meta["hook"].(string); hook == "" {
			return component{}, u.fail(call, "Hook 名称不能为空")
		}
	}
	return component{kind, name, meta}, nil
}

type model struct {
	fields   map[string]map[string]any
	defaults map[string]any
	sections map[string]map[string]any
	ui       map[string]any
}

func (u *unit) addModel(class *python.ClassDef) error {
	if _, exists := u.models[class.Name]; exists {
		return u.fail(class, "重复配置模型 %s", class.Name)
	}
	m := &model{fields: map[string]map[string]any{}, defaults: map[string]any{}, sections: map[string]map[string]any{}, ui: map[string]any{}}
	for _, node := range withoutDocstring(class.Body) {
		switch field := node.(type) {
		case *python.AnnAssign:
			if err := u.addField(m, field); err != nil {
				return err
			}
		case *python.Assign:
			if len(field.Targets) != 1 {
				return u.fail(field, "配置元数据需要一个名称")
			}
			key := nameOf(field.Targets[0])
			switch key {
			case "__ui_label__", "__ui_icon__", "__ui_order__", "__ui_description__", "__ui_collapsed__":
				value, err := u.literal(field.Value)
				if err != nil {
					return err
				}
				m.ui[key] = value
			default:
				return u.fail(field, "不支持配置模型属性 %s", key)
			}
		case *python.Pass:
		default:
			return u.fail(node, "配置模型只能包含静态字段")
		}
	}
	u.models[class.Name] = m
	return nil
}

func (u *unit) addField(m *model, field *python.AnnAssign) error {
	key := nameOf(field.Target)
	if key == "" {
		return u.fail(field, "配置字段需要静态名称")
	}
	if _, ok := m.fields[key]; ok {
		return u.fail(field, "重复配置字段 %s", key)
	}
	if _, ok := m.sections[key]; ok {
		return u.fail(field, "重复配置字段 %s", key)
	}
	options := map[string]any{}
	value := field.Value
	var factory string
	if call, ok := value.(*python.Call); ok && u.qualified(call.Func) == "maibot_sdk.Field" {
		if len(call.Args) > 1 {
			return u.fail(call, "Field 只接受一个位置参数")
		}
		value = nil
		if len(call.Args) == 1 {
			value = call.Args[0]
		}
		for _, kw := range call.Keywords {
			switch kw.Arg {
			case "default":
				if value != nil {
					return u.fail(kw, "重复配置字段默认值")
				}
				value = kw.Value
			case "default_factory":
				factory = nameOf(kw.Value)
				if factory == "" {
					return u.fail(kw, "动态配置 default_factory")
				}
			case "description", "title", "ge", "le", "gt", "lt", "min_length", "max_length", "pattern":
				literal, err := u.literal(kw.Value)
				if err != nil {
					return err
				}
				options[kw.Arg] = literal
			default:
				return u.fail(kw, "不支持配置字段属性 %s", kw.Arg)
			}
		}
	}
	if nested := u.models[nameOf(field.Annotation)]; nested != nil {
		if factory != nameOf(field.Annotation) || value != nil || len(nested.sections) > 0 {
			return u.fail(field, "配置节需要静态模型工厂，且只支持一层配置节")
		}
		section := map[string]any{"name": key, "title": key, "fields": nested.fields, "description": "", "icon": nil, "collapsed": false, "order": 0}
		for from, to := range map[string]string{"__ui_label__": "title", "__ui_icon__": "icon", "__ui_order__": "order", "__ui_description__": "description", "__ui_collapsed__": "collapsed"} {
			if v, ok := nested.ui[from]; ok {
				section[to] = v
			}
		}
		if desc, ok := options["description"]; ok {
			section["description"] = desc
		}
		m.sections[key] = section
		m.defaults[key] = nested.defaults
		return nil
	}
	typ, item := u.configType(field.Annotation)
	if typ == "" {
		return u.fail(field, "不支持配置字段类型")
	}
	var preset any
	required := value == nil && factory == ""
	switch factory {
	case "":
		if value != nil {
			var err error
			preset, err = u.literal(value)
			if err != nil {
				return err
			}
		}
	case "list":
		if typ != "array" || value != nil {
			return u.fail(field, "无效的列表工厂声明")
		}
		preset = []any{}
	case "dict":
		if typ != "object" || value != nil {
			return u.fail(field, "无效的字典工厂声明")
		}
		preset = map[string]any{}
	default:
		return u.fail(field, "不支持配置字段工厂 %s", factory)
	}
	kind := map[string]string{"boolean": "switch", "integer": "number", "number": "number", "array": "list", "object": "json", "string": "input"}[typ]
	meta := map[string]any{"name": key, "type": typ, "label": key, "description": "", "default": preset, "required": required, "ui_type": kind, "order": len(m.fields), "rows": 3}
	if item != "" {
		meta["item_type"] = item
	}
	for from, to := range map[string]string{"description": "description", "title": "label", "ge": "min", "le": "max", "gt": "exclusive_min", "lt": "exclusive_max", "min_length": "min_length", "max_length": "max_length", "pattern": "pattern"} {
		if v, ok := options[from]; ok {
			meta[to] = v
		}
	}
	m.fields[key] = meta
	if !required {
		m.defaults[key] = preset
	}
	return nil
}

func (u *unit) configType(expr python.Expr) (string, string) {
	simple := map[string]string{"bool": "boolean", "str": "string", "int": "integer", "float": "number", "list": "array", "dict": "object"}
	if typ := simple[nameOf(expr)]; typ != "" {
		return typ, ""
	}
	sub, ok := expr.(*python.Subscript)
	if !ok {
		return "", ""
	}
	switch {
	case nameOf(sub.Value) == "list" || u.qualified(sub.Value) == "typing.List":
		item := simple[nameOf(sub.Slice)]
		if item != "" {
			return "array", item
		}
	}
	return "", ""
}

func modelConfig(m *model, manifest Manifest) (map[string]any, map[string]any) {
	if m == nil {
		return nil, nil
	}
	sections := make(map[string]any, len(m.sections)+1)
	for key, value := range m.sections {
		sections[key] = value
	}
	if len(m.fields) > 0 {
		sections["general"] = map[string]any{"name": "general", "title": "常规", "fields": m.fields, "virtual": true}
	}
	return maps.Clone(m.defaults), map[string]any{
		"plugin_id":   manifest.ID,
		"plugin_info": map[string]any{"name": manifest.Name, "version": manifest.Version, "description": manifest.Description, "author": manifest.Author},
		"sections":    sections, "layout": map[string]any{"type": "auto", "tabs": []any{}},
	}
}

func readWebUI(root fs.FS) (map[string]any, error) {
	raw, err := readFile(root, "webui.json", 128<<10)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, diagnostic("webui.json", nil, "%v", err)
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil || data == nil {
		return nil, diagnostic("webui.json", nil, "需要 JSON 对象: %v", err)
	}
	pages, _ := data["pages"].([]any)
	for _, item := range pages {
		page, _ := item.(map[string]any)
		if page["mode"] != "custom" {
			continue
		}
		entry, _ := page["entry"].(string)
		if !fs.ValidPath(entry) || entry == "." {
			return nil, diagnostic("webui.json", nil, "自定义页面入口必须位于包内")
		}
		content, err := readFile(root, entry, 2<<20)
		if err != nil {
			return nil, diagnostic(entry, nil, "%v", err)
		}
		page["document"] = string(content)
	}
	return data, nil
}
