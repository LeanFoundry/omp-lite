package script

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	lua "github.com/yuin/gopher-lua"
)

const maxLuaDepth = 64

// luaNodeBytes is what one converted value counts against the budget, besides
// the bytes of its strings and keys.
const luaNodeBytes = 32

// luaNull stands for JSON null inside tables: gopher-lua drops a nil table
// value, which would delete object keys and turn arrays with holes into
// objects. Scripts reach it as omp.json.null. It is shared by every call, so
// its metatable is protected: a script cannot attach one that outlives it.
var luaNull = func() *lua.LUserData {
	meta := &lua.LTable{}
	meta.RawSetString("__metatable", lua.LString("omp.json.null is read-only"))
	return &lua.LUserData{Metatable: meta}
}()

// luaArrayMark is the metatable key that tags an empty table built from a JSON
// array, so it converts back to [] rather than {}.
const luaArrayMark = "__omp_json_array"

func emptyArray(L *lua.LState) *lua.LTable {
	table := L.NewTable()
	meta := L.NewTable()
	meta.RawSetString(luaArrayMark, lua.LTrue)
	table.Metatable = meta
	return table
}

// goToLua converts a JSON-like Go value into Lua values. Unknown types go
// through encoding/json so callback results stay usable.
func goToLua(L *lua.LState, value any) lua.LValue {
	switch v := value.(type) {
	case nil:
		return lua.LNil
	case lua.LValue:
		return v
	case bool:
		return lua.LBool(v)
	case string:
		return lua.LString(v)
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return lua.LNumber(f)
		}
		return lua.LString(v)
	case float64:
		return lua.LNumber(v)
	case float32:
		return lua.LNumber(v)
	case int:
		return lua.LNumber(v)
	case int8:
		return lua.LNumber(v)
	case int16:
		return lua.LNumber(v)
	case int32:
		return lua.LNumber(v)
	case int64:
		return lua.LNumber(v)
	case uint:
		return lua.LNumber(v)
	case uint8:
		return lua.LNumber(v)
	case uint16:
		return lua.LNumber(v)
	case uint32:
		return lua.LNumber(v)
	case uint64:
		return lua.LNumber(v)
	case []any:
		if len(v) == 0 {
			return emptyArray(L)
		}
		table := L.NewTable()
		for i, item := range v {
			table.RawSetInt(i+1, goToLuaElem(L, item))
		}
		return table
	case map[string]any:
		table := L.NewTable()
		for key, item := range v {
			table.RawSetString(key, goToLuaElem(L, item))
		}
		return table
	case []string:
		if len(v) == 0 {
			return emptyArray(L)
		}
		table := L.NewTable()
		for i, item := range v {
			table.RawSetInt(i+1, lua.LString(item))
		}
		return table
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return lua.LString(fmt.Sprintf("%v", v))
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return lua.LString(fmt.Sprintf("%v", v))
		}
		return goToLua(L, decoded)
	}
}

// goToLuaElem converts a table element, mapping nil to luaNull.
func goToLuaElem(L *lua.LState, item any) lua.LValue {
	if item == nil {
		return luaNull
	}
	return goToLua(L, item)
}

// luaToGo converts one Lua value into JSON-serializable Go values. Contiguous
// integer-keyed tables become arrays; other tables become objects with string
// keys. Cycles, functions, userdata and threads are errors.
//
// A table is written out once per reference, so a small shared value can be
// huge: budget, in bytes and shared by the calls given it, and ctx bound that.
func luaToGo(ctx context.Context, value lua.LValue, budget *int) (any, error) {
	return luaToGoDepth(ctx, value, budget, map[*lua.LTable]bool{}, 0)
}

func luaToGoDepth(ctx context.Context, value lua.LValue, budget *int, seen map[*lua.LTable]bool, depth int) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	*budget -= luaNodeBytes
	if text, ok := value.(lua.LString); ok {
		*budget -= len(text)
	}
	if *budget < 0 {
		return nil, errors.New("value is too large for the memory limit")
	}
	if depth > maxLuaDepth {
		return nil, fmt.Errorf("value nesting exceeds %d levels", maxLuaDepth)
	}
	switch v := value.(type) {
	case *lua.LNilType:
		return nil, nil
	case lua.LBool:
		return bool(v), nil
	case lua.LString:
		return string(v), nil
	case lua.LNumber:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("number %v is not JSON-serializable", f)
		}
		return f, nil
	case *lua.LTable:
		if seen[v] {
			return nil, errors.New("value contains a cycle")
		}
		seen[v] = true
		defer delete(seen, v)

		maxIndex := 0
		count := 0
		array := true
		v.ForEach(func(key, _ lua.LValue) {
			number, ok := key.(lua.LNumber)
			if !ok {
				array = false
				return
			}
			index := int(number)
			if float64(index) != float64(number) || index < 1 {
				array = false
				return
			}
			if index > maxIndex {
				maxIndex = index
			}
			count++
		})
		if array && maxIndex > 0 && count == maxIndex {
			out := make([]any, maxIndex)
			for i := 1; i <= maxIndex; i++ {
				item, err := luaToGoDepth(ctx, v.RawGetInt(i), budget, seen, depth+1)
				if err != nil {
					return nil, err
				}
				out[i-1] = item
			}
			return out, nil
		}
		if meta, ok := v.Metatable.(*lua.LTable); ok && count == 0 && meta.RawGetString(luaArrayMark) == lua.LTrue {
			return []any{}, nil
		}
		out := make(map[string]any, count)
		var convertErr error
		v.ForEach(func(key, item lua.LValue) {
			if convertErr != nil {
				return
			}
			name, ok := luaKey(key)
			if !ok {
				convertErr = fmt.Errorf("table key %s is not a string or number", key.Type().String())
				return
			}
			*budget -= len(name)
			converted, err := luaToGoDepth(ctx, item, budget, seen, depth+1)
			if err != nil {
				convertErr = err
				return
			}
			out[name] = converted
		})
		if convertErr != nil {
			return nil, convertErr
		}
		return out, nil
	case *lua.LUserData:
		if v == luaNull {
			return nil, nil
		}
		return nil, fmt.Errorf("%s values are not JSON-serializable", value.Type().String())
	default:
		return nil, fmt.Errorf("%s values are not JSON-serializable", value.Type().String())
	}
}

func luaKey(key lua.LValue) (string, bool) {
	switch v := key.(type) {
	case lua.LString:
		return string(v), true
	case lua.LNumber:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", false
		}
		if f == math.Trunc(f) {
			return fmt.Sprintf("%d", int64(f)), true
		}
		return fmt.Sprintf("%g", f), true
	default:
		return "", false
	}
}
