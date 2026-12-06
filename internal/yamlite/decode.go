package yamlite

import (
	"encoding"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// ScalarUnmarshaler позволяет типу самостоятельно разбирать скалярное значение.
type ScalarUnmarshaler interface {
	UnmarshalYAMLScalar(value string) error
}

// Options — параметры декодирования.
type Options struct {
	// KnownFieldsOnly — неизвестные ключи отображений считаются ошибкой.
	KnownFieldsOnly bool
	// Expand вызывается для каждого скаляра перед присвоением (например, подстановка ${ENV}).
	Expand func(string) (string, error)
}

// DecodeError — ошибка с путём до поля.
type DecodeError struct {
	Path string
	Line int
	Msg  string
}

func (e *DecodeError) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("%s (line %d): %s", e.Path, e.Line, e.Msg)
	}
	return fmt.Sprintf("%s: %s", e.Path, e.Msg)
}

// Unmarshal разбирает данные и декодирует их в out (указатель).
func Unmarshal(data []byte, out any, opts Options) error {
	n, err := Parse(data)
	if err != nil {
		return err
	}
	return Decode(n, out, opts)
}

// Decode декодирует дерево в out (указатель).
func Decode(n *Node, out any, opts Options) error {
	v := reflect.ValueOf(out)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return fmt.Errorf("yamlite: Decode requires non-nil pointer")
	}
	d := &decoder{opts: opts}
	return d.decode(n, v.Elem(), "$")
}

type decoder struct{ opts Options }

var (
	durationType        = reflect.TypeOf(time.Duration(0))
	scalarUnmarshalerT  = reflect.TypeOf((*ScalarUnmarshaler)(nil)).Elem()
	textUnmarshalerType = reflect.TypeOf((*encoding.TextUnmarshaler)(nil)).Elem()
)

func (d *decoder) fail(n *Node, path, format string, a ...any) error {
	line := 0
	if n != nil {
		line = n.Line
	}
	return &DecodeError{Path: path, Line: line, Msg: fmt.Sprintf(format, a...)}
}

func (d *decoder) scalar(n *Node, path string) (string, error) {
	if d.opts.Expand == nil {
		return n.Value, nil
	}
	v, err := d.opts.Expand(n.Value)
	if err != nil {
		return "", d.fail(n, path, "%v", err)
	}
	return v, nil
}

func (d *decoder) decode(n *Node, v reflect.Value, path string) error {
	if n == nil || n.Kind == NullNode {
		// null оставляет значение по умолчанию (zero или заранее выставленное)
		return nil
	}
	// Пользовательские разборщики скаляров.
	if n.Kind == ScalarNode && v.CanAddr() {
		pv := v.Addr()
		if pv.Type().Implements(scalarUnmarshalerT) {
			s, err := d.scalar(n, path)
			if err != nil {
				return err
			}
			if err := pv.Interface().(ScalarUnmarshaler).UnmarshalYAMLScalar(s); err != nil {
				return d.fail(n, path, "%v", err)
			}
			return nil
		}
		if pv.Type().Implements(textUnmarshalerType) {
			s, err := d.scalar(n, path)
			if err != nil {
				return err
			}
			if err := pv.Interface().(encoding.TextUnmarshaler).UnmarshalText([]byte(s)); err != nil {
				return d.fail(n, path, "%v", err)
			}
			return nil
		}
	}
	if v.Type() == durationType {
		if n.Kind != ScalarNode {
			return d.fail(n, path, "expected duration, got %s", n.Kind)
		}
		s, err := d.scalar(n, path)
		if err != nil {
			return err
		}
		dur, err := time.ParseDuration(s)
		if err != nil {
			return d.fail(n, path, "invalid duration %q (examples: 30s, 5m, 1h30m)", s)
		}
		v.SetInt(int64(dur))
		return nil
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			v.Set(reflect.New(v.Type().Elem()))
		}
		return d.decode(n, v.Elem(), path)
	case reflect.Interface:
		if v.NumMethod() != 0 {
			return d.fail(n, path, "cannot decode into non-empty interface")
		}
		g, err := d.generic(n, path)
		if err != nil {
			return err
		}
		if g != nil {
			v.Set(reflect.ValueOf(g))
		}
		return nil
	case reflect.Struct:
		return d.decodeStruct(n, v, path)
	case reflect.Map:
		if n.Kind != MapNode {
			return d.fail(n, path, "expected mapping, got %s", n.Kind)
		}
		if v.Type().Key().Kind() != reflect.String {
			return d.fail(n, path, "only string map keys are supported")
		}
		if v.IsNil() {
			v.Set(reflect.MakeMap(v.Type()))
		}
		for _, k := range n.Keys {
			ev := reflect.New(v.Type().Elem()).Elem()
			if err := d.decode(n.Map[k], ev, path+"."+k); err != nil {
				return err
			}
			v.SetMapIndex(reflect.ValueOf(k).Convert(v.Type().Key()), ev)
		}
		return nil
	case reflect.Slice:
		if n.Kind != SeqNode {
			return d.fail(n, path, "expected sequence, got %s", n.Kind)
		}
		s := reflect.MakeSlice(v.Type(), len(n.Seq), len(n.Seq))
		for i, item := range n.Seq {
			if err := d.decode(item, s.Index(i), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		v.Set(s)
		return nil
	}
	if n.Kind != ScalarNode {
		return d.fail(n, path, "expected scalar, got %s", n.Kind)
	}
	s, err := d.scalar(n, path)
	if err != nil {
		return err
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(s)
	case reflect.Bool:
		if n.Quoted {
			return d.fail(n, path, "expected boolean, got quoted string %q", s)
		}
		switch s {
		case "true", "True", "TRUE":
			v.SetBool(true)
		case "false", "False", "FALSE":
			v.SetBool(false)
		default:
			return d.fail(n, path, "expected boolean (true/false), got %q", s)
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		i, err := strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 0, v.Type().Bits())
		if err != nil {
			return d.fail(n, path, "expected integer, got %q", s)
		}
		v.SetInt(i)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		u, err := strconv.ParseUint(strings.ReplaceAll(s, "_", ""), 0, v.Type().Bits())
		if err != nil {
			return d.fail(n, path, "expected unsigned integer, got %q", s)
		}
		v.SetUint(u)
	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(s, v.Type().Bits())
		if err != nil || math.IsNaN(f) {
			return d.fail(n, path, "expected number, got %q", s)
		}
		v.SetFloat(f)
	default:
		return d.fail(n, path, "unsupported target type %s", v.Type())
	}
	return nil
}

func fieldName(f reflect.StructField) (string, bool) {
	tag := f.Tag.Get("yaml")
	if tag == "-" || !f.IsExported() {
		return "", false
	}
	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		name = strings.ToLower(f.Name[:1]) + f.Name[1:]
	}
	return name, true
}

func (d *decoder) decodeStruct(n *Node, v reflect.Value, path string) error {
	if n.Kind != MapNode {
		return d.fail(n, path, "expected mapping, got %s", n.Kind)
	}
	t := v.Type()
	idx := make(map[string]int, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		if name, ok := fieldName(t.Field(i)); ok {
			idx[name] = i
		}
	}
	for _, k := range n.Keys {
		i, ok := idx[k]
		if !ok {
			if d.opts.KnownFieldsOnly {
				return d.fail(n.Map[k], path+"."+k, "unknown field")
			}
			continue
		}
		if err := d.decode(n.Map[k], v.Field(i), path+"."+k); err != nil {
			return err
		}
	}
	return nil
}

// generic превращает узел в map[string]any / []any / string / bool / int64 / float64.
func (d *decoder) generic(n *Node, path string) (any, error) {
	switch n.Kind {
	case NullNode:
		return nil, nil
	case MapNode:
		m := make(map[string]any, len(n.Keys))
		for _, k := range n.Keys {
			v, err := d.generic(n.Map[k], path+"."+k)
			if err != nil {
				return nil, err
			}
			m[k] = v
		}
		return m, nil
	case SeqNode:
		s := make([]any, 0, len(n.Seq))
		for i, item := range n.Seq {
			v, err := d.generic(item, fmt.Sprintf("%s[%d]", path, i))
			if err != nil {
				return nil, err
			}
			s = append(s, v)
		}
		return s, nil
	}
	s, err := d.scalar(n, path)
	if err != nil {
		return nil, err
	}
	if n.Quoted {
		return s, nil
	}
	switch s {
	case "true", "True", "TRUE":
		return true, nil
	case "false", "False", "FALSE":
		return false, nil
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i, nil
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		return f, nil
	}
	return s, nil
}

// Merge глубоко сливает b поверх a и возвращает новый узел.
// Отображения сливаются рекурсивно, скаляры заменяются, последовательности заменяются,
// кроме путей из appendPaths (например "registries"), где они конкатенируются.
func Merge(a, b *Node, appendPaths map[string]bool) *Node {
	return merge(a, b, "", appendPaths)
}

func merge(a, b *Node, path string, ap map[string]bool) *Node {
	if b == nil || b.Kind == NullNode {
		if a == nil {
			return b
		}
		return a
	}
	if a == nil || a.Kind == NullNode {
		return b
	}
	if a.Kind == MapNode && b.Kind == MapNode {
		out := newMap(a.Line)
		for _, k := range a.Keys {
			out.Keys = append(out.Keys, k)
			out.Map[k] = a.Map[k]
		}
		for _, k := range b.Keys {
			p := k
			if path != "" {
				p = path + "." + k
			}
			if av, ok := out.Map[k]; ok {
				out.Map[k] = merge(av, b.Map[k], p, ap)
			} else {
				out.Keys = append(out.Keys, k)
				out.Map[k] = b.Map[k]
			}
		}
		return out
	}
	if a.Kind == SeqNode && b.Kind == SeqNode && ap[path] {
		out := &Node{Kind: SeqNode, Line: a.Line}
		out.Seq = append(append(out.Seq, a.Seq...), b.Seq...)
		return out
	}
	return b
}
