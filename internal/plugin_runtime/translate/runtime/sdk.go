package runtime

import (
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"MaiGo/plugins/sdk"
)

type Path struct {
	Root     string
	Writable bool
	entry    string
}

func AsPath(value any) Path {
	if p, ok := value.(Path); ok {
		return p
	}
	panic(fmt.Errorf("Path 只能使用 SDK 授予的路径"))
}

func (p Path) join(value any) Path {
	segment := str(value)
	if !fs.ValidPath(segment) || strings.ContainsAny(segment, `\:`) {
		panic(fmt.Errorf("路径必须位于插件目录内"))
	}
	p.entry = path.Join(p.entry, segment)
	return p
}

func (p Path) name() string { return filepath.Join(p.Root, filepath.FromSlash(p.entry)) }

func (p Path) method(name string, args []any) any {
	if p.Root == "" {
		panic(fmt.Errorf("插件尚无授予的数据目录"))
	}
	root, err := os.OpenRoot(p.Root)
	if err != nil {
		panic(err)
	}
	defer root.Close()
	entry := filepath.FromSlash(p.entry)
	if entry == "" {
		entry = "."
	}
	switch name {
	case "exists":
		_, err := root.Stat(entry)
		if err != nil && !os.IsNotExist(err) {
			panic(err)
		}
		return err == nil
	case "read_text":
		checkEncoding(args, 0)
		f, err := root.Open(entry)
		if err != nil {
			panic(err)
		}
		defer f.Close()
		raw, err := io.ReadAll(io.LimitReader(f, (8<<20)+1))
		if err != nil {
			panic(err)
		}
		if len(raw) > 8<<20 {
			panic(fmt.Errorf("文本超过 8 MiB"))
		}
		return strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	case "write_text":
		if !p.Writable {
			panic(fmt.Errorf("插件资源目录只读"))
		}
		checkEncoding(args, 1)
		message := str(args[0])
		if err := root.WriteFile(entry, []byte(message), 0o600); err != nil {
			panic(err)
		}
		return length(message)
	}
	panic(fmt.Errorf("不支持路径方法 %s", name))
}

func checkEncoding(args []any, index int) {
	if index >= len(args) || args[index] == nil {
		return
	}
	if name := strings.ToLower(str(args[index])); name != "utf-8" && name != "utf8" {
		panic(fmt.Errorf("只支持 UTF-8 编码"))
	}
}

func Method(target any, name string, args []any) any {
	if p, ok := target.(Path); ok {
		return p.method(name, args)
	}
	if name == "get" {
		if item, ok := object(target)[str(args[0])]; ok {
			return item
		}
		if len(args) > 1 {
			return args[1]
		}
		return nil
	}
	s := str(target)
	switch name {
	case "strip":
		if len(args) > 0 && args[0] != nil {
			return strings.Trim(s, str(args[0]))
		}
		return strings.TrimSpace(s)
	case "lower":
		return strings.ToLower(s)
	case "upper":
		return strings.ToUpper(s)
	case "startswith":
		return strings.HasPrefix(s, str(args[0]))
	case "endswith":
		return strings.HasSuffix(s, str(args[0]))
	case "replace":
		n := -1
		if len(args) > 2 {
			n = int(integer(args[2]))
		}
		return strings.Replace(s, str(args[0]), str(args[1]), n)
	case "split":
		var pieces []string
		if len(args) == 0 || args[0] == nil {
			if len(args) > 1 {
				panic(fmt.Errorf("空白拆分不支持 maxsplit"))
			}
			pieces = strings.Fields(s)
		} else {
			sep := str(args[0])
			if sep == "" {
				panic(fmt.Errorf("分隔符不能为空"))
			}
			n := -1
			if len(args) > 1 {
				limit := integer(args[1])
				if limit >= 0 {
					n = int(min(limit, int64(len(s))) + 1)
				}
			}
			pieces = strings.SplitN(s, sep, n)
		}
		out := make([]any, len(pieces))
		for i, piece := range pieces {
			out[i] = piece
		}
		return out
	case "join":
		items := Items(args[0])
		pieces := make([]string, len(items))
		for i, v := range items {
			pieces[i] = str(v)
		}
		return strings.Join(pieces, s)
	}
	panic(fmt.Errorf("不支持字符串方法 %s", name))
}

func Builtin(name string, args []any) any {
	var value any
	if len(args) > 0 {
		value = args[0]
	}
	switch name {
	case "str":
		if len(args) == 0 {
			return ""
		}
		return text(value)
	case "len":
		return length(value)
	case "bool":
		return Truth(value)
	case "int":
		if len(args) == 0 {
			return int64(0)
		}
		if x, ok := asInteger(value); ok {
			return x
		}
		if s, ok := value.(string); ok {
			return Must(strconv.ParseInt(strings.TrimSpace(s), 10, 64))
		}
		x := number(value)
		if x < math.MinInt64 || x >= math.MaxInt64 || math.IsNaN(x) {
			panic(fmt.Errorf("整数溢出 64 位范围"))
		}
		return int64(x)
	case "float":
		if len(args) == 0 {
			return float64(0)
		}
		if s, ok := value.(string); ok {
			return Must(strconv.ParseFloat(strings.TrimSpace(s), 64))
		}
		return number(value)
	case "list":
		if len(args) == 0 {
			return []any{}
		}
		return append([]any{}, Items(value)...)
	case "dict":
		if len(args) == 0 {
			return map[string]any{}
		}
		return maps.Clone(object(value))
	case "reversed":
		items := append([]any{}, Items(value)...)
		slices.Reverse(items)
		return items
	case "range":
		return rangeItems(args)
	}
	panic(fmt.Errorf("未知内置函数 %s", name))
}

func rangeItems(args []any) []any {
	var start int64
	stop, step := integer(args[0]), int64(1)
	if len(args) >= 2 {
		start, stop = stop, integer(args[1])
	}
	if len(args) == 3 {
		step = integer(args[2])
	}
	if step == 0 {
		panic(fmt.Errorf("range 步长不能为 0"))
	}
	out := []any{}
	for i := start; (step > 0 && i < stop) || (step < 0 && i > stop); i += step {
		if len(out) >= 1<<20 {
			panic(fmt.Errorf("range 超过 1048576 项"))
		}
		out = append(out, i)
		if (step > 0 && i > math.MaxInt64-step) || (step < 0 && i < math.MinInt64-step) {
			break
		}
	}
	return out
}

func Capability(ctx *sdk.Context, name string, args map[string]any) any {
	value := Must(ctx.Call(name, args))
	result, ok := value.(map[string]any)
	if !ok || result["success"] == nil {
		return value
	}
	if name == "render.html2png" || name == "web.search" || name == "web.fetch" {
		if v, exists := result["result"]; exists {
			return v
		}
	}
	if strings.HasPrefix(name, "config.") {
		if v, exists := result["value"]; exists {
			return v
		}
	}
	if strings.HasPrefix(name, "send.") {
		if args["return_details"] == true {
			sent, exists := result["sent"]
			if !exists {
				sent = result["success"]
			}
			return map[string]any{"sent": Truth(sent), "message_id": result["message_id"]}
		}
		return Truth(result["success"])
	}
	return result
}

func ComponentResult(kind string, value any, err error) (any, error) {
	switch kind {
	case "EVENT_HANDLER":
		if err != nil {
			return map[string]any{"success": false, "continue_processing": true}, nil
		}
		out := map[string]any{"success": true, "continue_processing": true}
		if payload, ok := value.(map[string]any); ok {
			if blocked, ok := payload["blocked"]; ok {
				out["continue_processing"] = !Truth(blocked)
			} else if next, ok := payload["continue_processing"]; ok {
				out["continue_processing"] = Truth(next)
			}
			out["modified_message"] = payload["modified_message"]
			out["custom_result"] = payload["custom_result"]
		} else if value != nil {
			out["custom_result"] = value
		}
		return out, nil
	case "HOOK_HANDLER":
		if err != nil {
			return map[string]any{"success": false, "action": "continue", "error_message": err.Error()}, nil
		}
		out := map[string]any{"success": true, "action": "continue"}
		if payload, ok := value.(map[string]any); ok {
			if action, ok := payload["action"].(string); ok && strings.TrimSpace(action) != "" {
				out["action"] = strings.ToLower(strings.TrimSpace(action))
			}
			out["modified_kwargs"] = payload["modified_kwargs"]
			out["custom_result"] = payload["custom_result"]
		} else if value != nil {
			out["custom_result"] = value
		}
		return out, nil
	}
	return value, err
}

func Documents(source string, extension map[string]any) ([]sdk.WebUIDocument, error) {
	root, err := os.OpenRoot(source)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	out := []sdk.WebUIDocument{}
	pages, _ := extension["pages"].([]any)
	for _, item := range pages {
		page, _ := item.(map[string]any)
		if page["mode"] != "custom" {
			continue
		}
		id, _ := page["id"].(string)
		entry, _ := page["entry"].(string)
		file, err := root.Open(filepath.FromSlash(entry))
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(io.LimitReader(file, (2<<20)+1))
		_ = file.Close()
		if err != nil {
			return nil, err
		}
		if len(body) > 2<<20 {
			return nil, fmt.Errorf("页面 %s 超过 2 MiB", entry)
		}
		out = append(out, sdk.WebUIDocument{ID: id, Entry: entry, Document: string(body)})
	}
	return out, nil
}

func ValidateConfig(config, schema map[string]any) (map[string]any, error) {
	sections, _ := schema["sections"].(map[string]any)
	for name, raw := range sections {
		section := raw.(map[string]any)
		values := config
		if section["virtual"] != true {
			var ok bool
			values, ok = config[name].(map[string]any)
			if !ok && config[name] != nil {
				return nil, fmt.Errorf("%s 必须为配置表", name)
			}
		}
		fields := section["fields"].(map[string]any)
		for key, rawField := range fields {
			field := rawField.(map[string]any)
			v, ok := values[key]
			if !ok && field["required"] != true {
				continue
			}
			if err := validateField(v, field); err != nil {
				return nil, fmt.Errorf("%s.%s: %w", name, key, err)
			}
		}
	}
	return config, nil
}

func validateField(value any, field map[string]any) error {
	kind := field["type"].(string)
	if !hasType(value, kind) {
		return fmt.Errorf("需要 %s", kind)
	}
	if isNumber(value) && kind != "boolean" {
		for key, op := range map[string]string{"min": "GtE", "max": "LtE", "exclusive_min": "Gt", "exclusive_max": "Lt"} {
			if v := field[key]; isNumber(v) && !compare(op, value, v) {
				return fmt.Errorf("不满足 %s=%v", key, v)
			}
		}
	}
	if s, ok := value.(string); ok {
		if p, ok := field["pattern"].(string); ok {
			match, err := regexp.MatchString(p, s)
			if err != nil || !match {
				return fmt.Errorf("不匹配 %s", p)
			}
		}
	}
	for key, op := range map[string]string{"min_length": "GtE", "max_length": "LtE"} {
		if n := field[key]; isNumber(n) && !compare(op, length(value), n) {
			return fmt.Errorf("不满足 %s=%v", key, n)
		}
	}
	if item, ok := field["item_type"].(string); ok {
		for _, v := range list(value) {
			if !hasType(v, item) {
				return fmt.Errorf("列表项需要 %s", item)
			}
		}
	}
	return nil
}

func hasType(value any, kind string) bool {
	switch kind {
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "integer":
		_, ok := value.(int64)
		return ok
	case "number":
		_, boolean := value.(bool)
		return !boolean && isNumber(value)
	case "string":
		_, ok := value.(string)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	}
	return false
}
