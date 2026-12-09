package gooruntime

import (
	"encoding/json"
	"testing"
)

func TestDomainAndPrecision(t *testing.T) {
	j, e := Parse(`{"n":9007199254740993,"null":null,"arr":[true,"中文",{}]}`)
	if e != nil {
		t.Fatal(e)
	}
	n, e := j.Get("n").Int64()
	if e != nil || n != 9007199254740993 {
		t.Fatal(n, e)
	}
	if !j.Get("null").IsNull() || j.Get("missing").Exists() || j.Get("arr").Get(-1).Exists() {
		t.Fatal("missing/null")
	}
	if e = j.Set("name", "goo"); e != nil {
		t.Fatal(e)
	}
	b, e := json.Marshal(j)
	if e != nil {
		t.Fatal(e)
	}
	var decoded Json
	if e = json.Unmarshal(b, &decoded); e != nil {
		t.Fatal(e)
	}
	if decoded.Get("name").String() != "goo" || decoded.Get("arr").Len() != 3 {
		t.Fatal(string(b))
	}
	if _, e = decoded.Get("arr").AsString(); e == nil {
		t.Fatal("implicit conversion")
	}
}
func TestInvalidJSON(t *testing.T) {
	for _, s := range []string{"1 2", "[1,]", "NaN", "{", ""} {
		if _, e := Parse(s); e == nil {
			t.Errorf("accepted %q", s)
		}
	}
}
