package jsonschema

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrueSubschemaDoesNotEvaluateChildren(t *testing.T) {
	applicators := map[string]string{
		"$ref":             `"$ref":"#/$defs/any","$defs":{"any":true}`,
		"$dynamicRef":      `"$dynamicRef":"#/$defs/any","$defs":{"any":true}`,
		"allOf":            `"allOf":[true]`,
		"anyOf":            `"anyOf":[true]`,
		"oneOf":            `"oneOf":[true]`,
		"if":               `"if":true`,
		"then":             `"if":{},"then":true`,
		"else":             `"if":false,"else":true`,
		"dependentSchemas": `"dependentSchemas":{"extra":true}`,
	}
	for name, applicator := range applicators {
		t.Run(name, func(t *testing.T) {
			schema, err := NewCompiler().Compile([]byte(`{` + applicator + `,"unevaluatedProperties":false,"unevaluatedItems":false}`))
			require.NoError(t, err)

			obj := map[string]any{"extra": 1}
			assert.False(t, schema.ValidateJSON([]byte(`{"extra":1}`)).IsValid())
			assert.False(t, schema.ValidateMap(obj).IsValid())
			assert.False(t, schema.Validate(obj).IsValid())
			assert.False(t, schema.ValidateStruct(struct {
				Extra int `json:"extra"`
			}{1}).IsValid())
			assert.True(t, schema.ValidateJSON([]byte(`{}`)).IsValid())
			if name != "dependentSchemas" {
				assert.False(t, schema.ValidateJSON([]byte(`[1]`)).IsValid())
			}
			assert.True(t, schema.ValidateJSON([]byte(`[]`)).IsValid())
		})
	}
}

func TestUnevaluatedItemsIgnoresIndexesOfNestedArrays(t *testing.T) {
	schema, err := NewCompiler().Compile([]byte(`{
		"unevaluatedItems": {"type": "array", "items": {"type": "string"}}
	}`))
	require.NoError(t, err)

	assert.True(t, schema.ValidateJSON([]byte(`[["a","b"],["c"]]`)).IsValid())
	assert.False(t, schema.ValidateJSON([]byte(`[["a","b"],1]`)).IsValid())
	assert.True(t, schema.Validate([][]string{{"a", "b"}, {"c"}}).IsValid())
	assert.False(t, schema.Validate([][]int{{1, 2}, {3}}).IsValid())
}

func TestUnevaluatedPropertiesWithGoObjects(t *testing.T) {
	type record struct {
		Key   string `json:"key"`
		Value int    `json:"value"`
		Extra int    `json:"extra,omitempty"`
	}
	schema := compileTestSchema(t, `{
		"properties":{"key":true},
		"dependentSchemas":{"key":{"properties":{"value":true}}},
		"unevaluatedProperties":false
	}`)
	assert.True(t, schema.ValidateStruct(&record{Key: "a", Value: 2}).IsValid())
	assert.False(t, schema.ValidateStruct(&record{Key: "a", Value: 2, Extra: 3}).IsValid())
	assert.True(t, schema.Validate(map[string]int{"key": 1, "value": 2}).IsValid())
	assert.False(t, schema.Validate(map[string]int{"key": 1, "value": 2, "extra": 3}).IsValid())
}

func TestUnevaluatedItemsWithTypedArrays(t *testing.T) {
	schema := compileTestSchema(t, `{"if":true,"prefixItems":[true],"unevaluatedItems":false}`)
	assert.True(t, schema.Validate([]int{1}).IsValid())
	assert.False(t, schema.Validate([]int{1, 2}).IsValid())
	assert.False(t, schema.Validate([2]int{1, 2}).IsValid())
	assert.False(t, schema.ValidateJSON([]byte(`[1,2]`)).IsValid())
}

func TestUnevaluatedItemsWithPointerElements(t *testing.T) {
	schema := compileTestSchema(t, `{"unevaluatedItems":{"minimum":1,"minLength":2}}`)
	assert.True(t, schema.Validate([]*int{new(2)}).IsValid())
	assert.False(t, schema.Validate([]*string{new("x")}).IsValid())
}

func TestUnevaluatedPropertiesWithPointerValues(t *testing.T) {
	schema := compileTestSchema(t, `{"unevaluatedProperties":{"minimum":1,"minLength":2}}`)
	assert.True(t, schema.Validate(map[string]*int{"x": new(2)}).IsValid())
	assert.False(t, schema.Validate(map[string]*string{"x": new("x")}).IsValid())
}

func TestUnevaluatedNestedBytes(t *testing.T) {
	data := []byte("42")
	for keyword, input := range map[string]any{
		"unevaluatedItems":      [][]byte{data},
		"unevaluatedProperties": map[string]*[]byte{"x": &data},
	} {
		t.Run(keyword, func(t *testing.T) {
			array := compileTestSchema(t, `{"`+keyword+`":{"const":[52,50]}}`)
			number := compileTestSchema(t, `{"`+keyword+`":{"const":42}}`)
			assert.True(t, array.Validate(input).IsValid())
			assert.False(t, number.Validate(input).IsValid())
		})
	}
}

func TestStructArrayComparison(t *testing.T) {
	type record struct {
		X [][]int
		Y []time.Time
	}
	schema := compileTestSchema(t, `{"properties":{
		"X":{"const":[null]},
		"Y":{"enum":[["1970-01-01T00:00:00Z"]]}
	}}`)
	data := record{X: [][]int{nil}, Y: []time.Time{time.Unix(0, 0).UTC()}}
	assert.True(t, schema.ValidateStruct(data).IsValid())
	rest := compileTestSchema(t, `{"unevaluatedProperties":{"const":[null]}}`)
	assert.True(t, rest.ValidateStruct(struct{ X [][]int }{data.X}).IsValid())
	data.X[0] = []int{}
	assert.False(t, schema.ValidateStruct(data).IsValid())
	assert.False(t, rest.ValidateStruct(struct{ X [][]int }{data.X}).IsValid())
}

func TestUnevaluatedPropertiesWithSliceFields(t *testing.T) {
	type nested []nested
	cycle := make(nested, 1)
	cycle[0] = cycle
	reject := compileTestSchema(t, `{"unevaluatedProperties":false}`)
	assert.False(t, reject.ValidateStruct(&struct{ X nested }{cycle}).IsValid())

	// A byte slice inside a struct is an array, even if it contains valid JSON.
	schema := compileTestSchema(t, `{"unevaluatedProperties":{"type":"array","items":{"type":"integer"}}}`)
	assert.True(t, schema.ValidateStruct(struct{ X []byte }{[]byte("42")}).IsValid())

	shared := []int{1, 2}
	exact := compileTestSchema(t, `{"unevaluatedProperties":{"const":[[1,2],[1,2],[1]]}}`)
	assert.True(t, exact.ValidateStruct(struct{ X [][]int }{[][]int{shared, shared, shared[:1]}}).IsValid())
}
