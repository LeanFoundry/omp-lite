package settings

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

var durationType = reflect.TypeFor[time.Duration]()

// decodeSection overlays the keys of m onto dst, a pointer to a struct that
// already holds its defaults. Fields are named by their json tags. A key the
// struct does not have is reported through warn and ignored; a duration field
// accepts a Go duration string ("60s") or a number of seconds.
func decodeSection(dst any, m map[string]any, name string, warn func(string)) error {
	prepared, err := prepareStruct(reflect.TypeOf(dst).Elem(), m, name, warn)
	if err != nil {
		return err
	}
	data, err := json.Marshal(prepared)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// prepareStruct returns the entries of m that t has a field for, with
// duration values converted to nanoseconds. Null values are dropped, so the
// default stays.
func prepareStruct(t reflect.Type, m map[string]any, path string, warn func(string)) (map[string]any, error) {
	fields := map[string]reflect.Type{}
	for i := range t.NumField() {
		f := t.Field(i)
		if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); name != "" && name != "-" {
			fields[name] = f.Type
		}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]any, len(m))
	for _, k := range keys {
		v := m[k]
		ft, known := fields[k]
		switch {
		case !known:
			warn(fmt.Sprintf("%s.%s is not a known key; ignored", path, k))
		case v == nil:
		case ft == durationType:
			d, err := toDuration(v)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", path, k, err)
			}
			out[k] = int64(d)
		case ft.Kind() == reflect.Struct:
			sub, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s.%s must be a mapping", path, k)
			}
			p, err := prepareStruct(ft, sub, path+"."+k, warn)
			if err != nil {
				return nil, err
			}
			out[k] = p
		default:
			out[k] = v
		}
	}
	return out, nil
}

// toDuration reads a duration written as a Go duration string or as seconds.
func toDuration(v any) (time.Duration, error) {
	switch t := v.(type) {
	case string:
		d, err := time.ParseDuration(strings.TrimSpace(t))
		if err != nil {
			return 0, fmt.Errorf("%q is not a duration such as 30s or 2m", t)
		}
		return d, nil
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) || math.Abs(t) > float64(math.MaxInt64)/float64(time.Second) {
			return 0, fmt.Errorf("%v seconds is out of range", t)
		}
		return time.Duration(t * float64(time.Second)), nil
	}
	return 0, fmt.Errorf("%v is not a duration", v)
}

// mergeSections returns base overlaid with top: a key of top replaces the key
// of base as a whole.
func mergeSections(base, top map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(top))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range top {
		out[k] = v
	}
	return out
}

// stringMap converts the values of an environment section to strings:
// strings as they are and numbers and booleans as they print.
func stringMap(m map[string]any, name string) (map[string]string, error) {
	out := make(map[string]string, len(m))
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		switch x := m[k].(type) {
		case nil:
		case string:
			out[k] = x
		case bool:
			out[k] = fmt.Sprint(x)
		case float64:
			out[k] = strconv.FormatFloat(x, 'f', -1, 64)
		default:
			return nil, fmt.Errorf("%s.%s must be a string, number or boolean", name, k)
		}
	}
	return out, nil
}
