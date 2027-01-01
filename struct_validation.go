package jsonschema

// Struct Validation Semantics
//
// This file implements JSON Schema validation for Go structs with special handling
// for omitempty, omitzero, and required field semantics.
//
// Key Concepts:
//
// 1. isEmptyValue: Used for `omitempty` tag behavior
//    - Determines if a field should be omitted from JSON serialization
//    - Empty values: nil pointers, zero-length collections, zero numbers, false booleans, zero time.Time
//    - Follows standard JSON encoding/json package semantics
//
// 2. isMissingValue: Used for `required` field validation
//    - Determines if a required field is present with a meaningful value
//    - Missing values: nil pointers, empty strings, zero-length collections, zero time.Time
//    - Non-missing: All numeric values (including 0), false for booleans
//    - Rationale: Required numeric/boolean fields can legitimately have zero/false values
//
// 3. isZeroValue: Used for `omitzero` tag behavior (Go 1.24+)
//    - Uses IsZero() method when available (time.Time, custom types)
//    - Falls back to reflect.Value.IsZero() for built-in types
//
// The distinction ensures that:
// - `required` validation allows zero values for numbers/booleans (0, false are valid)
// - `omitempty` follows JSON marshaling behavior
// - `omitzero` provides strict zero-value checking

import (
	stdjson "encoding/json"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kaptinlin/jsonpointer"
)

// FieldCache stores parsed field information for a struct type
type FieldCache struct {
	FieldsByName map[string]FieldInfo
	FieldCount   int
}

// FieldInfo contains metadata for a struct field
type FieldInfo struct {
	Index     int          // Field index in the struct
	JSONName  string       // JSON field name (after processing tags)
	Omitempty bool         // Whether the field has omitempty tag
	Omitzero  bool         // Whether the field has omitzero tag
	Type      reflect.Type // Field type
}

type structField struct {
	index     []int
	typ       reflect.Type
	omitEmpty bool
	omitZero  bool
}

var fieldCacheMap sync.Map // map[reflect.Type]map[string]structField

// getFieldCache retrieves or creates cached field information for a struct type.
func getFieldCache(structType reflect.Type) map[string]structField {
	if cached, ok := fieldCacheMap.Load(structType); ok {
		return cached.(map[string]structField)
	}

	fields, _ := fieldCacheMap.LoadOrStore(structType, parseStructType(structType))
	return fields.(map[string]structField)
}

// parseStructType promotes exported fields from anonymous structs without an
// explicit JSON name. Shallow fields win, then tagged fields at the same depth.
// A tie at the winning priority hides the name.
func parseStructType(structType reflect.Type) map[string]structField {
	type embedded struct {
		index     []int
		ambiguous bool
	}
	type candidate struct {
		structField
		tagged    bool
		ambiguous bool
	}

	visited := make(map[reflect.Type]bool)
	current := map[reflect.Type]embedded{structType: {}}
	candidates := make(map[string]candidate)

	for depth := 1; len(current) > 0; depth++ {
		for typ := range current {
			visited[typ] = true
		}

		next := make(map[reflect.Type]embedded)
		for typ, parent := range current {
			for field := range typ.Fields() {
				tag := field.Tag.Get("json")
				if tag == "-" {
					continue
				}
				name, options, _ := strings.Cut(tag, ",")
				tagged := name != ""

				if field.Anonymous && !tagged {
					embeddedType := field.Type
					if embeddedType.Kind() == reflect.Pointer {
						embeddedType = embeddedType.Elem()
					}
					if embeddedType.Kind() == reflect.Struct {
						if visited[embeddedType] {
							continue
						}
						// Expand each type once per depth. Every descendant of
						// a repeated path also has multiple candidates.
						if entry, exists := next[embeddedType]; exists {
							entry.ambiguous = true
							next[embeddedType] = entry
						} else {
							next[embeddedType] = embedded{
								index:     slices.Concat(parent.index, field.Index),
								ambiguous: parent.ambiguous,
							}
						}
						continue
					}
				}
				if !field.IsExported() {
					continue
				}

				if !tagged {
					name = field.Name
				}
				previous, exists := candidates[name]
				if exists && len(previous.index) < depth {
					continue
				}
				switch {
				case !exists || (tagged && !previous.tagged):
					candidates[name] = candidate{
						structField: structField{
							index:     slices.Concat(parent.index, field.Index),
							typ:       field.Type,
							omitEmpty: strings.Contains(options, "omitempty"),
							omitZero:  strings.Contains(options, "omitzero"),
						},
						tagged:    tagged,
						ambiguous: parent.ambiguous,
					}
				case tagged == previous.tagged:
					previous.ambiguous = true
					candidates[name] = previous
				}
			}
		}
		current = next
	}

	fields := make(map[string]structField, len(candidates))
	for name, field := range candidates {
		if !field.ambiguous {
			fields[name] = field.structField
		}
	}
	return fields
}

// fieldByIndex returns an invalid value when a nil embedding hides the field.
func fieldByIndex(structValue reflect.Value, index []int) reflect.Value {
	if len(index) == 1 {
		return structValue.Field(index[0])
	}
	fieldValue, err := structValue.FieldByIndexErr(index)
	if err != nil {
		return reflect.Value{}
	}
	return fieldValue
}

// isZeroValue checks if a reflect.Value represents a zero value for omitzero behavior
// This uses the IsZero() method when available, following Go 1.24 omitzero semantics
func isZeroValue(rv reflect.Value) bool {
	// Check if the value has an IsZero method (like time.Time, custom types)
	if rv.CanInterface() {
		if zeroChecker, ok := rv.Interface().(interface{ IsZero() bool }); ok {
			// A nil pointer may inherit IsZero from its value type.
			if v := reflect.ValueOf(zeroChecker); v.Kind() == reflect.Pointer && v.IsNil() {
				return true
			}
			return zeroChecker.IsZero()
		}
	}

	// Fall back to reflect.Value.IsZero() for built-in types
	return rv.IsZero()
}

// shouldOmitField determines if a field should be omitted based on omitempty/omitzero tags
// or because it sits behind a nil embedded pointer
func shouldOmitField(fieldInfo structField, fieldValue reflect.Value) bool {
	return !fieldValue.IsValid() ||
		fieldInfo.omitZero && isZeroValue(fieldValue) ||
		fieldInfo.omitEmpty && isEmptyValue(fieldValue)
}

// isEmptyValue checks if a reflect.Value represents an empty value for omitempty behavior
func isEmptyValue(rv reflect.Value) bool {
	switch rv.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return rv.Len() == 0
	case reflect.Bool:
		return !rv.Bool() // For omitempty, false is considered empty
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return rv.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return rv.Float() == 0
	case reflect.Interface, reflect.Pointer:
		return rv.IsNil()
	case reflect.Struct:
		return isZeroValue(rv)
	case reflect.Uintptr, reflect.Complex64, reflect.Complex128, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return false
	default:
		return false
	}
}

// isMissingValue checks if a reflect.Value represents a missing value for required validation
func isMissingValue(rv reflect.Value) bool {
	switch rv.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Interface, reflect.Pointer:
		return rv.IsNil()
	case reflect.Struct:
		return isZeroValue(rv)
	case reflect.String:
		// For required fields, empty string is considered missing
		return rv.String() == ""
	case reflect.Slice, reflect.Map, reflect.Array:
		// For required fields, empty collections are considered missing
		return rv.Len() == 0
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64, reflect.Uintptr, reflect.Complex64, reflect.Complex128,
		reflect.Chan, reflect.Func, reflect.UnsafePointer:
		// Numeric types and special types: non-zero values are considered present
		return false
	default:
		// Fallback for any other types
		return false
	}
}

// Preserve nested bytes for the field schema without treating them as
// a top-level JSON document.
type byteArray []byte

// extractValue converts one Go value without walking nested containers.
func extractValue(rv reflect.Value) any {
	if rv.Kind() == reflect.Pointer {
		value, ok := indirectJSONValue(rv)
		if !ok {
			// Keep cycles unsupported by JSON equality, distinct from null.
			return rv.Interface()
		}
		rv = value
	}
	if !rv.IsValid() || !rv.CanInterface() || (rv.Kind() == reflect.Slice && rv.IsNil()) {
		return nil
	}
	value := rv.Interface()
	if rv.Kind() == reflect.Interface {
		return value
	}
	if v, ok := value.(time.Time); ok {
		return v.Format(time.RFC3339)
	}
	if rv.Kind() == reflect.Slice {
		if isRawJSON(rv.Type()) {
			return stdjson.RawMessage(rv.Bytes())
		}
		if isBase64Slice(rv.Type()) {
			return byteArray(rv.Bytes())
		}
	}
	return value
}

// Struct fields need converted array elements even for whole-value comparisons
// such as const and enum. Preserve shared and cyclic references within a field.
func (s *Schema) extractFieldValue(rv reflect.Value, converted map[jsonVisit][]any) any {
	value := extractValue(rv)
	switch value.(type) {
	case byteArray, stdjson.RawMessage:
		return s.preprocessByteInput(value)
	}
	array := reflect.ValueOf(value)
	if rv.Kind() == reflect.Interface || !isArrayKind(array.Kind()) {
		return value
	}
	// The original pointer identifies a fixed array reached through a cycle.
	visit, tracked := referenceJSONVisit(rv)
	if items, ok := converted[visit]; ok {
		return items
	}
	items := make([]any, array.Len())
	if converted == nil {
		converted = make(map[jsonVisit][]any)
	}
	if tracked {
		converted[visit] = items
	}
	itemSchema := s.Items
	if itemSchema == nil {
		itemSchema = s
	}
	for i := range items {
		items[i] = itemSchema.extractFieldValue(array.Index(i), converted)
	}
	return items
}

// evaluateObjectStruct handles validation for Go structs
func evaluateObjectStruct(schema *Schema, structValue reflect.Value, evaluatedProps map[string]bool, _ map[int]bool, dynamicScope *DynamicScope) ([]*EvaluationResult, []*EvaluationError) {
	var results []*EvaluationResult
	var errors []*EvaluationError

	fieldCache := getFieldCache(structValue.Type())
	appendEvaluation := func(moreResults []*EvaluationResult, err *EvaluationError) {
		results = append(results, moreResults...)
		if err != nil {
			errors = append(errors, err)
		}
	}

	if schema.Properties != nil {
		propertiesResults, propertiesErrors := evaluatePropertiesStruct(schema, structValue, fieldCache, evaluatedProps, dynamicScope)
		results = append(results, propertiesResults...)
		errors = append(errors, propertiesErrors...)
	}
	if schema.PatternProperties != nil {
		appendEvaluation(evaluatePatternPropertiesStruct(schema, structValue, fieldCache, evaluatedProps, dynamicScope))
	}
	if schema.AdditionalProperties != nil {
		appendEvaluation(evaluateAdditionalPropertiesStruct(schema, structValue, fieldCache, evaluatedProps, dynamicScope))
	}
	if schema.PropertyNames != nil {
		appendEvaluation(evaluatePropertyNamesStruct(schema, structValue, fieldCache, evaluatedProps, dynamicScope))
	}

	if len(schema.Required) > 0 {
		if err := evaluateRequiredStruct(schema, structValue, fieldCache); err != nil {
			errors = append(errors, err)
		}
	}
	if len(schema.DependentRequired) > 0 {
		if err := evaluateDependentRequiredStruct(schema, structValue, fieldCache); err != nil {
			errors = append(errors, err)
		}
	}
	if schema.MaxProperties != nil || schema.MinProperties != nil {
		if err := evaluatePropertyCountStruct(schema, structValue, fieldCache); err != nil {
			errors = append(errors, err)
		}
	}

	return results, errors
}

// objectMembers exposes the same visible fields to dependentSchemas and
// unevaluatedProperties that ordinary object validation sees.
func (s *Schema) objectMembers(instance any, evaluated map[string]bool) map[string]any {
	if object, ok := instance.(map[string]any); ok {
		return object
	}
	rv, _ := indirectJSONValue(reflect.ValueOf(instance))
	if rv.Kind() == reflect.Struct {
		fields := getFieldCache(rv.Type())
		object := make(map[string]any, len(fields))
		for name, field := range fields {
			unevaluated := s.UnevaluatedProperties != nil && !evaluated[name]
			if !unevaluated && s.DependentSchemas[name] == nil {
				continue
			}
			value := fieldByIndex(rv, field.index)
			if shouldOmitField(field, value) {
				continue
			}
			if unevaluated && s.UnevaluatedProperties.Boolean == nil {
				object[name] = s.UnevaluatedProperties.extractFieldValue(value, nil)
			} else {
				object[name] = nil // Only field presence matters.
			}
		}
		return object
	}
	if rv.Kind() == reflect.Map && rv.Type().Key().Kind() == reflect.String {
		object := make(map[string]any, rv.Len())
		for it := rv.MapRange(); it.Next(); {
			value := it.Value()
			if value.Kind() == reflect.Pointer || (value.Kind() == reflect.Slice && value.Type().Elem().Kind() == reflect.Uint8) {
				object[it.Key().String()] = extractValue(value)
			} else {
				object[it.Key().String()] = value.Interface()
			}
		}
		return object
	}
	return nil
}

// evaluatePropertiesStruct validates struct properties against schema properties
func evaluatePropertiesStruct(schema *Schema, structValue reflect.Value, fieldCache map[string]structField, evaluatedProps map[string]bool, dynamicScope *DynamicScope) ([]*EvaluationResult, []*EvaluationError) {
	var results []*EvaluationResult
	var errors []*EvaluationError
	var invalidProperties []string

	for propName, propSchema := range *schema.Properties {
		evaluatedProps[propName] = true

		var value any
		if fieldInfo, exists := fieldCache[propName]; exists {
			fieldValue := fieldByIndex(structValue, fieldInfo.index)
			if shouldOmitField(fieldInfo, fieldValue) {
				continue
			}
			value = propSchema.extractFieldValue(fieldValue, nil)
		} else if !slices.Contains(schema.Required, propName) || propSchema.Default != nil {
			continue
		}

		result, _, _ := propSchema.evaluate(value, dynamicScope)
		result.setPropertyPaths("/properties", propName)
		result.SetSchemaLocation(schema.SchemaLocation(result.EvaluationPath))
		results = append(results, result)
		if !result.IsValid() {
			invalidProperties = append(invalidProperties, propName)
		}
	}

	if len(invalidProperties) > 0 {
		errors = append(errors, createPropertyValidationError(invalidProperties))
	}

	return results, errors
}

// evaluateRequiredStruct validates required fields for structs
func evaluateRequiredStruct(schema *Schema, structValue reflect.Value, fieldCache map[string]structField) *EvaluationError {
	var missingFields []string

	for _, requiredField := range schema.Required {
		fieldInfo, exists := fieldCache[requiredField]
		if !exists {
			missingFields = append(missingFields, requiredField)
			continue
		}

		fieldValue := fieldByIndex(structValue, fieldInfo.index)

		// Check if field is missing or empty
		if !fieldValue.IsValid() || isMissingValue(fieldValue) {
			missingFields = append(missingFields, requiredField)
		}
	}

	return createRequiredValidationError(missingFields)
}

// evaluatePropertyCountStruct validates maxProperties and minProperties for structs
func evaluatePropertyCountStruct(schema *Schema, structValue reflect.Value, fieldCache map[string]structField) *EvaluationError {
	// Count actual non-empty properties (considering omitempty)
	actualCount := 0
	for _, fieldInfo := range fieldCache {
		fieldValue := fieldByIndex(structValue, fieldInfo.index)
		if !shouldOmitField(fieldInfo, fieldValue) {
			actualCount++
		}
	}

	if schema.MaxProperties != nil && float64(actualCount) > *schema.MaxProperties {
		return NewEvaluationError("maxProperties", "too_many_properties",
			"Value should have at most {max_properties} properties", map[string]any{
				"max_properties": *schema.MaxProperties,
			})
	}

	if schema.MinProperties != nil && float64(actualCount) < *schema.MinProperties {
		return NewEvaluationError("minProperties", "too_few_properties",
			"Value should have at least {min_properties} properties", map[string]any{
				"min_properties": *schema.MinProperties,
			})
	}

	return nil
}

// evaluatePatternPropertiesStruct validates struct properties against pattern properties
func evaluatePatternPropertiesStruct(schema *Schema, structValue reflect.Value, fieldCache map[string]structField, evaluatedProps map[string]bool, dynamicScope *DynamicScope) ([]*EvaluationResult, *EvaluationError) {
	var results []*EvaluationResult
	var invalidProperties []string

	for jsonName, fieldInfo := range fieldCache {
		if evaluatedProps[jsonName] {
			continue
		}

		fieldValue := fieldByIndex(structValue, fieldInfo.index)
		if shouldOmitField(fieldInfo, fieldValue) {
			continue
		}

		for pattern, patternSchema := range *schema.PatternProperties {
			re := schema.regexpForPatternProperty(pattern)
			if re == nil {
				continue
			}
			if re.MatchString(jsonName) {
				evaluatedProps[jsonName] = true
				result, _, _ := patternSchema.evaluate(patternSchema.extractFieldValue(fieldValue, nil), dynamicScope)
				if result != nil {
					result.setPropertyPaths("/patternProperties", jsonName)
					result.SetSchemaLocation(schema.SchemaLocation("/patternProperties/" + jsonpointer.EscapeToken(pattern)))
					results = append(results, result)
					if !result.IsValid() {
						invalidProperties = append(invalidProperties, jsonName)
					}
				}
				break
			}
		}
	}

	if len(invalidProperties) > 0 {
		return results, createPatternPropertyValidationError(invalidProperties)
	}

	return results, nil
}

// evaluateAdditionalPropertiesStruct validates struct properties against additional properties
func evaluateAdditionalPropertiesStruct(schema *Schema, structValue reflect.Value, fieldCache map[string]structField, evaluatedProps map[string]bool, dynamicScope *DynamicScope) ([]*EvaluationResult, *EvaluationError) {
	var results []*EvaluationResult
	var invalidProperties []string

	for jsonName, fieldInfo := range fieldCache {
		if evaluatedProps[jsonName] {
			continue
		}

		fieldValue := fieldByIndex(structValue, fieldInfo.index)
		if shouldOmitField(fieldInfo, fieldValue) {
			continue
		}

		value := schema.AdditionalProperties.extractFieldValue(fieldValue, nil)
		result, _, _ := schema.AdditionalProperties.evaluate(value, dynamicScope)
		if result != nil {
			result.setPropertyPaths("/additionalProperties", jsonName)
			result.SetSchemaLocation(schema.SchemaLocation("/additionalProperties"))
			results = append(results, result)
			if !result.IsValid() {
				invalidProperties = append(invalidProperties, jsonName)
			}
		}
		evaluatedProps[jsonName] = true
	}

	if len(invalidProperties) > 0 {
		return results, createValidationError(
			"additional_property_mismatch",
			"additionalProperties",
			"Additional property {property} does not match the schema",
			"Additional properties {properties} do not match the schema",
			invalidProperties,
		)
	}

	return results, nil
}

// evaluatePropertyNamesStruct validates struct property names
func evaluatePropertyNamesStruct(schema *Schema, structValue reflect.Value, fieldCache map[string]structField, _ map[string]bool, dynamicScope *DynamicScope) ([]*EvaluationResult, *EvaluationError) {
	if schema.PropertyNames == nil {
		return nil, nil
	}

	var results []*EvaluationResult
	var invalidProperties []string

	for jsonName, fieldInfo := range fieldCache {
		fieldValue := fieldByIndex(structValue, fieldInfo.index)
		if shouldOmitField(fieldInfo, fieldValue) {
			continue
		}

		result, _, _ := schema.PropertyNames.evaluate(jsonName, dynamicScope)
		if result != nil {
			result.setPropertyPaths("/propertyNames", jsonName)
			result.SetSchemaLocation(schema.SchemaLocation("/propertyNames"))
			results = append(results, result)
			if !result.IsValid() {
				invalidProperties = append(invalidProperties, jsonName)
			}
		}
	}

	if len(invalidProperties) > 0 {
		return results, createValidationError(
			"property_name_mismatch",
			"propertyNames",
			"Property name {property} does not match the schema",
			"Property names {properties} do not match the schema",
			invalidProperties,
		)
	}

	return results, nil
}

// evaluateDependentRequiredStruct validates dependent required properties for structs
func evaluateDependentRequiredStruct(schema *Schema, structValue reflect.Value, fieldCache map[string]structField) *EvaluationError {
	for propName, dependentRequired := range schema.DependentRequired {
		fieldInfo, exists := fieldCache[propName]
		if !exists {
			continue
		}
		if isEmptyValue(fieldByIndex(structValue, fieldInfo.index)) {
			continue
		}

		for _, requiredProp := range dependentRequired {
			depFieldInfo, depExists := fieldCache[requiredProp]
			if !depExists {
				return newDependentRequiredMissingError(requiredProp, propName)
			}
			if isMissingValue(fieldByIndex(structValue, depFieldInfo.index)) {
				return newDependentRequiredMissingError(requiredProp, propName)
			}
		}
	}

	return nil
}

func newDependentRequiredMissingError(requiredProp, propName string) *EvaluationError {
	return NewEvaluationError("dependentRequired", "dependent_required_missing",
		"Property {property} is required when {dependent_property} is present", map[string]any{
			"property":           requiredProp,
			"dependent_property": propName,
		})
}

func createPatternPropertyValidationError(invalidProperties []string) *EvaluationError {
	quotedProperties := make([]string, len(invalidProperties))
	for i, prop := range invalidProperties {
		quotedProperties[i] = "'" + prop + "'"
	}

	if len(quotedProperties) == 1 {
		return NewEvaluationError(
			"properties", "pattern_property_mismatch",
			"Property {property} does not match the pattern schema",
			map[string]any{"property": quotedProperties[0]},
		)
	}
	return NewEvaluationError(
		"properties", "pattern_properties_mismatch",
		"Properties {properties} do not match their pattern schemas",
		map[string]any{"properties": strings.Join(quotedProperties, ", ")},
	)
}

// createValidationError creates a validation error with proper formatting for single or multiple items
func createValidationError(errorType, keyword string, singleTemplate, multiTemplate string, invalidItems []string) *EvaluationError {
	if len(invalidItems) == 1 {
		return NewEvaluationError(keyword, errorType, singleTemplate, map[string]any{
			"property": invalidItems[0],
		})
	}
	if len(invalidItems) > 1 {
		return NewEvaluationError(keyword, errorType, multiTemplate, map[string]any{
			"properties": strings.Join(invalidItems, ", "),
		})
	}
	return nil
}

// createPropertyValidationError creates a validation error for property validation
func createPropertyValidationError(invalidProperties []string) *EvaluationError {
	return createValidationError(
		"property_mismatch",
		"properties",
		"Property {property} does not match the schema",
		"Properties {properties} do not match their schemas",
		invalidProperties,
	)
}

// createRequiredValidationError creates a validation error for required field validation
func createRequiredValidationError(missingFields []string) *EvaluationError {
	return createValidationError(
		"required_missing",
		"required",
		"Required property {property} is missing",
		"Required properties {properties} are missing",
		missingFields,
	)
}
