package jsonschema

import (
	"testing"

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

			assert.False(t, schema.ValidateJSON([]byte(`{"extra":1}`)).IsValid())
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
}
