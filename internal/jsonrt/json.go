// Package gooruntime provides Goo's complete JSON value type.
package gooruntime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
)

type Json struct {
	value   any
	present bool
}

func Value(v any) Json {
	switch x := v.(type) {
	case Json:
		return x
	case nil:
		return Null()
	case map[string]Json:
		return Object(x)
	case []Json:
		return Array(x)
	default:
		return Json{v, true}
	}
}
func Null() Json { return Json{nil, true} }
func Object(v map[string]Json) Json {
	if v == nil {
		v = map[string]Json{}
	}
	return Json{v, true}
}
func Array(v []Json) Json {
	if v == nil {
		v = []Json{}
	}
	return Json{v, true}
}
func (j Json) Exists() bool { return j.present }
func (j Json) IsNull() bool { return j.present && j.value == nil }
func (j Json) Get(key any) Json {
	switch v := j.value.(type) {
	case map[string]Json:
		k, ok := key.(string)
		if ok {
			return v[k]
		}
	case []Json:
		i, ok := key.(int)
		if ok && i >= 0 && i < len(v) {
			return v[i]
		}
	}
	return Json{}
}
func (j Json) Set(key any, value any) error {
	switch v := j.value.(type) {
	case map[string]Json:
		k, ok := key.(string)
		if ok {
			v[k] = Value(value)
			return nil
		}
	case []Json:
		i, ok := key.(int)
		if ok && i >= 0 && i < len(v) {
			v[i] = Value(value)
			return nil
		}
	}
	return fmt.Errorf("invalid JSON index %v", key)
}
func (j Json) String() string {
	if s, ok := j.value.(string); ok {
		return s
	}
	b, err := j.MarshalJSON()
	if err != nil {
		return "<invalid JSON>"
	}
	return string(b)
}
func (j Json) AsString() (string, error) {
	if s, ok := j.value.(string); ok {
		return s, nil
	}
	return "", fmt.Errorf("JSON value is not a string")
}
func (j Json) AsBool() (bool, error) {
	if b, ok := j.value.(bool); ok {
		return b, nil
	}
	return false, fmt.Errorf("JSON value is not a boolean")
}
func (j Json) Number() (json.Number, error) {
	b, err := j.MarshalJSON()
	if err != nil {
		return "", err
	}
	var v any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err = d.Decode(&v); err != nil {
		return "", err
	}
	if n, ok := v.(json.Number); ok {
		return n, nil
	}
	return "", fmt.Errorf("JSON value is not a number")
}
func (j Json) Int64() (int64, error) {
	n, e := j.Number()
	if e != nil {
		return 0, e
	}
	return strconv.ParseInt(string(n), 10, 64)
}
func (j Json) Float64() (float64, error) {
	n, e := j.Number()
	if e != nil {
		return 0, e
	}
	return n.Float64()
}
func (j Json) Len() int {
	switch v := j.value.(type) {
	case map[string]Json:
		return len(v)
	case []Json:
		return len(v)
	}
	return 0
}
func (j Json) MarshalJSON() ([]byte, error) { return json.Marshal(j.value) }
func (j *Json) UnmarshalJSON(b []byte) error {
	v, err := Parse(string(b))
	if err == nil {
		*j = v
	}
	return err
}
func Parse(s string) (Json, error) {
	d := json.NewDecoder(bytes.NewBufferString(s))
	d.UseNumber()
	var raw any
	if err := d.Decode(&raw); err != nil {
		return Json{}, err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("multiple JSON values")
		}
		return Json{}, err
	}
	return convert(raw), nil
}
func convert(v any) Json {
	switch x := v.(type) {
	case map[string]any:
		m := map[string]Json{}
		for k, v := range x {
			m[k] = convert(v)
		}
		return Object(m)
	case []any:
		a := make([]Json, len(x))
		for i, v := range x {
			a[i] = convert(v)
		}
		return Array(a)
	default:
		return Value(v)
	}
}
