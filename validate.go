package jsonschema

import (
	"fmt"
	"reflect"
	"slices"
)

// Validate checks if the given instance conforms to the schema.
// This method automatically detects the input type and delegates to the appropriate validation method.
func (s *Schema) Validate(instance any) *EvaluationResult {
	switch data := instance.(type) {
	case []byte:
		return s.ValidateJSON(data)
	case map[string]any:
		return s.ValidateMap(data)
	default:
		if bytes, ok := convertToByteSlice(instance); ok {
			return s.ValidateJSON(bytes)
		}
		return s.ValidateStruct(instance)
	}
}

// ValidateJSON validates JSON data provided as []byte.
// The input is guaranteed to be treated as JSON data and parsed accordingly.
func (s *Schema) ValidateJSON(data []byte) *EvaluationResult {
	var parsed any
	err := s.Compiler().jsonDecoder(data, &parsed)
	if err != nil {
		result := NewEvaluationResult(s)
		result.AddError(NewEvaluationError("format", "invalid_json", "Invalid JSON format"))
		return result
	}

	return s.validate(parsed)
}

// ValidateStruct validates Go struct data directly using reflection.
// This method uses cached reflection data for optimal performance.
func (s *Schema) ValidateStruct(instance any) *EvaluationResult {
	return s.validate(instance)
}

// ValidateMap validates map[string]any data directly.
// This method provides optimal performance for pre-parsed JSON data.
func (s *Schema) ValidateMap(data map[string]any) *EvaluationResult {
	return s.validate(data)
}

func (s *Schema) validate(instance any) *EvaluationResult {
	if !s.compiled {
		if err := s.checkReferenceReadiness(make(map[*Schema]bool)); err != nil {
			return NewEvaluationResult(s).AddError(err)
		}
	}
	dynamicScope := NewDynamicScope()
	result, _, _ := s.evaluate(instance, dynamicScope)
	return result
}

// Check uncompiled caller-owned graphs before evaluating any applicator. An
// unresolved schema must not become valid through not or an unused branch.
func (s *Schema) checkReferenceReadiness(visited map[*Schema]bool) *EvaluationError {
	if s == nil || s.compiled || visited[s] {
		return nil
	}
	visited[s] = true
	for _, ref := range []struct {
		keyword string
		value   string
		target  *Schema
	}{
		{"$ref", s.Ref, s.ResolvedRef},
		{"$dynamicRef", s.DynamicRef, s.ResolvedDynamicRef},
	} {
		if ref.value != "" && ref.target == nil {
			return NewEvaluationError(ref.keyword, "unresolved_reference", "Unresolved schema reference '{ref}'", map[string]any{"ref": ref.value})
		}
		if err := ref.target.checkReferenceReadiness(visited); err != nil {
			return err
		}
	}
	var err *EvaluationError
	s.forEachChild(func(child *Schema) {
		if err == nil {
			err = child.checkReferenceReadiness(visited)
		}
	})
	return err
}

// processJSONBytes handles []byte input with smart JSON parsing
func (s *Schema) processJSONBytes(jsonBytes []byte) (any, error) {
	var parsed any
	err := s.Compiler().jsonDecoder(jsonBytes, &parsed)
	if err == nil {
		return parsed, nil
	}

	// Only return error if it looks like intended JSON
	if len(jsonBytes) > 0 && (jsonBytes[0] == '{' || jsonBytes[0] == '[') {
		return nil, err
	}

	// Otherwise, keep original bytes for validation as byte array
	return jsonBytes, nil
}

func (s *Schema) evaluate(instance any, dynamicScope *DynamicScope) (*EvaluationResult, map[string]bool, map[int]bool) {
	instance = s.preprocessByteInput(instance)

	if dynamicScope.ContainsEvaluation(s, instance) {
		result := NewEvaluationResult(s)
		evaluatedProps := make(map[string]bool)
		evaluatedItems := make(map[int]bool)
		s.processBasicValidationWithoutRefs(instance, result, evaluatedProps, evaluatedItems)
		return result, evaluatedProps, evaluatedItems
	}

	dynamicScope.Push(s, instance)
	defer dynamicScope.Pop()

	result := NewEvaluationResult(s)
	evaluatedProps := make(map[string]bool)
	evaluatedItems := make(map[int]bool)

	if s.Boolean != nil {
		if err := s.evaluateBoolean(instance, evaluatedProps, evaluatedItems); err != nil {
			result.AddError(err)
		}
		return result, evaluatedProps, evaluatedItems
	}

	s.processReferences(instance, dynamicScope, result, evaluatedProps, evaluatedItems)
	if s.Ref != "" && s.Dialect().refIgnoresSiblings() {
		return result, evaluatedProps, evaluatedItems
	}

	s.processValidationKeywords(instance, dynamicScope, result, evaluatedProps, evaluatedItems)

	return result, evaluatedProps, evaluatedItems
}

// preprocessByteInput handles []byte input intelligently
func (s *Schema) preprocessByteInput(instance any) any {
	jsonBytes, ok := instance.([]byte)
	if !ok {
		return instance
	}

	parsed, err := s.processJSONBytes(jsonBytes)
	if err != nil {
		return &jsonParseError{}
	}

	return parsed
}

type jsonParseError struct{}

// processReferences handles $ref and $dynamicRef evaluation
func (s *Schema) processReferences(instance any, dynamicScope *DynamicScope, result *EvaluationResult, evaluatedProps map[string]bool, evaluatedItems map[int]bool) {
	if _, ok := instance.(*jsonParseError); ok {
		result.AddError(NewEvaluationError("format", "invalid_json", "Invalid JSON format in byte array"))
		return
	}

	if s.ResolvedRef != nil {
		refResult, props, items := s.ResolvedRef.evaluate(instance, dynamicScope)
		if refResult != nil {
			result.AddDetail(refResult)
			if !refResult.IsValid() {
				result.AddError(NewEvaluationError("$ref", "ref_mismatch", "Value does not match the reference schema"))
			}
		}
		mergeStringMaps(evaluatedProps, props)
		mergeIntMaps(evaluatedItems, items)
	}

	if s.ResolvedDynamicRef != nil {
		s.processDynamicRef(instance, dynamicScope, result, evaluatedProps, evaluatedItems)
	}
}

// processDynamicRef handles $dynamicRef evaluation
func (s *Schema) processDynamicRef(instance any, dynamicScope *DynamicScope, result *EvaluationResult, evaluatedProps map[string]bool, evaluatedItems map[int]bool) {
	anchorSchema := s.ResolvedDynamicRef
	_, anchor := splitRef(s.DynamicRef)

	if !isJSONPointer(anchor) {
		if dynamicAnchor := s.ResolvedDynamicRef.DynamicAnchor; dynamicAnchor != "" {
			if schema := dynamicScope.LookupDynamicAnchor(dynamicAnchor); schema != nil {
				anchorSchema = schema
			}
		}
	}

	dynamicRefResult, props, items := anchorSchema.evaluate(instance, dynamicScope)
	if dynamicRefResult != nil {
		result.AddDetail(dynamicRefResult)
		if !dynamicRefResult.IsValid() {
			result.AddError(NewEvaluationError("$dynamicRef", "dynamic_ref_mismatch", "Value does not match the dynamic reference schema"))
		}
	}

	mergeStringMaps(evaluatedProps, props)
	mergeIntMaps(evaluatedItems, items)
}

// processValidationKeywords handles all validation keywords
func (s *Schema) processValidationKeywords(instance any, dynamicScope *DynamicScope, result *EvaluationResult, evaluatedProps map[string]bool, evaluatedItems map[int]bool) {
	// Basic type validation
	if !s.disableValidation {
		s.processBasicValidation(instance, result)
	}

	// Logical operations
	s.processLogicalOperations(instance, dynamicScope, result, evaluatedProps, evaluatedItems)

	// Conditional logic
	s.processConditionalLogic(instance, dynamicScope, result, evaluatedProps, evaluatedItems)

	// Type-specific validation
	s.processTypeSpecificValidation(instance, dynamicScope, result, evaluatedProps, evaluatedItems)

	// Content validation
	s.processContentValidation(instance, dynamicScope, result, evaluatedProps, evaluatedItems)
}

// processBasicValidationWithoutRefs handles basic validation without following references (for circular reference cases)
func (s *Schema) processBasicValidationWithoutRefs(instance any, result *EvaluationResult, evaluatedProps map[string]bool, evaluatedItems map[int]bool) {
	// Process basic validation that doesn't involve references
	if !s.disableValidation {
		s.processBasicValidation(instance, result)
	}

	// Process type-specific validation but without following schema references
	if !s.disableValidation && s.hasNumericValidation() {
		errors := evaluateNumeric(s, instance)
		s.addErrors(result, errors)
	}

	if !s.disableValidation && s.hasStringValidation() {
		errors := evaluateString(s, instance)
		s.addErrors(result, errors)
	}

	if s.Format != nil {
		if err := evaluateFormat(s, instance); err != nil {
			result.AddError(err)
		}
	}

	// For object validation, only validate basic constraints without following references
	if s.hasObjectValidation() {
		s.processObjectValidationWithoutRefs(instance, result, evaluatedProps)
	}

	// For array validation, validate basic constraints without following item references
	if s.hasArrayValidation() {
		s.processArrayValidationWithoutRefs(instance, result, evaluatedItems)
	}
}

// processBasicValidation handles basic validation keywords
func (s *Schema) processBasicValidation(instance any, result *EvaluationResult) {
	if s.Type != nil {
		if err := evaluateType(s, instance); err != nil {
			result.AddError(err)
		}
	}

	if s.Enum != nil {
		if err := evaluateEnum(s, instance); err != nil {
			result.AddError(err)
		}
	}

	if s.Const != nil {
		if err := evaluateConst(s, instance); err != nil {
			result.AddError(err)
		}
	}
}

// processLogicalOperations handles allOf, anyOf, oneOf, not
func (s *Schema) processLogicalOperations(instance any, dynamicScope *DynamicScope, result *EvaluationResult, evaluatedProps map[string]bool, evaluatedItems map[int]bool) {
	if s.AllOf != nil {
		results, err := evaluateAllOf(s, instance, evaluatedProps, evaluatedItems, dynamicScope)
		s.addResultsAndError(result, results, err)
	}

	if s.AnyOf != nil {
		results, err := evaluateAnyOf(s, instance, evaluatedProps, evaluatedItems, dynamicScope)
		s.addResultsAndError(result, results, err)
	}

	if s.OneOf != nil {
		results, err := evaluateOneOf(s, instance, evaluatedProps, evaluatedItems, dynamicScope)
		s.addResultsAndError(result, results, err)
	}

	if s.Not != nil {
		evalResult, err := evaluateNot(s, instance, evaluatedProps, evaluatedItems, dynamicScope)
		if evalResult != nil {
			result.AddDetail(evalResult)
		}
		if err != nil {
			result.AddError(err)
		}
	}
}

// processConditionalLogic handles if/then/else
func (s *Schema) processConditionalLogic(instance any, dynamicScope *DynamicScope, result *EvaluationResult, evaluatedProps map[string]bool, evaluatedItems map[int]bool) {
	if s.If != nil || s.Then != nil || s.Else != nil {
		results, err := evaluateConditional(s, instance, evaluatedProps, evaluatedItems, dynamicScope)
		s.addResultsAndError(result, results, err)
	}
}

// processTypeSpecificValidation handles array, object, string, and numeric validation
func (s *Schema) processTypeSpecificValidation(instance any, dynamicScope *DynamicScope, result *EvaluationResult, evaluatedProps map[string]bool, evaluatedItems map[int]bool) {
	// Array validation
	if s.hasArrayValidation() {
		results, errors := evaluateArray(s, instance, evaluatedProps, evaluatedItems, dynamicScope)
		s.addResultsAndErrors(result, results, errors)
	}

	// Numeric validation
	if !s.disableValidation && s.hasNumericValidation() {
		errors := evaluateNumeric(s, instance)
		s.addErrors(result, errors)
	}

	// String validation
	if !s.disableValidation && s.hasStringValidation() {
		errors := evaluateString(s, instance)
		s.addErrors(result, errors)
	}

	if s.Format != nil {
		if err := evaluateFormat(s, instance); err != nil {
			result.AddError(err)
		}
	}

	// Object validation
	if s.hasObjectValidation() {
		results, errors := evaluateObject(s, instance, evaluatedProps, evaluatedItems, dynamicScope)
		s.addResultsAndErrors(result, results, errors)
	}

	// Dependent schemas
	if s.DependentSchemas != nil {
		results, err := evaluateDependentSchemas(s, instance, evaluatedProps, evaluatedItems, dynamicScope)
		s.addResultsAndError(result, results, err)
	}

	// Unevaluated properties and items
	s.processUnevaluatedValidation(instance, dynamicScope, result, evaluatedProps, evaluatedItems)
}

// processContentValidation handles content encoding/media type/schema
func (s *Schema) processContentValidation(instance any, dynamicScope *DynamicScope, result *EvaluationResult, evaluatedProps map[string]bool, evaluatedItems map[int]bool) {
	if s.ContentEncoding != nil || s.ContentMediaType != nil || s.ContentSchema != nil {
		contentResult, err := evaluateContent(s, instance, evaluatedProps, evaluatedItems, dynamicScope)
		if contentResult != nil {
			result.AddDetail(contentResult)
		}
		if err != nil {
			result.AddError(err)
		}
	}
}

// processUnevaluatedValidation handles unevaluated properties and items
func (s *Schema) processUnevaluatedValidation(instance any, dynamicScope *DynamicScope, result *EvaluationResult, evaluatedProps map[string]bool, evaluatedItems map[int]bool) {
	if s.UnevaluatedProperties != nil {
		results, err := evaluateUnevaluatedProperties(s, instance, evaluatedProps, evaluatedItems, dynamicScope)
		s.addResultsAndError(result, results, err)
	}

	if s.UnevaluatedItems != nil {
		results, err := evaluateUnevaluatedItems(s, instance, evaluatedProps, evaluatedItems, dynamicScope)
		s.addResultsAndError(result, results, err)
	}
}

// Helper methods for checking if schema has specific validation types.
func (s *Schema) hasArrayValidation() bool {
	return len(s.PrefixItems) > 0 || s.Items != nil || s.Contains != nil ||
		s.MaxContains != nil || s.MinContains != nil || s.MaxItems != nil ||
		s.MinItems != nil || s.UniqueItems != nil
}

func (s *Schema) hasNumericValidation() bool {
	return s.MultipleOf != nil || s.Maximum != nil || s.ExclusiveMaximum != nil ||
		s.Minimum != nil || s.ExclusiveMinimum != nil
}

func (s *Schema) hasStringValidation() bool {
	return s.MaxLength != nil || s.MinLength != nil || s.Pattern != nil
}

func (s *Schema) hasObjectValidation() bool {
	return s.Properties != nil || s.PatternProperties != nil || s.AdditionalProperties != nil ||
		s.PropertyNames != nil || s.MaxProperties != nil || s.MinProperties != nil ||
		len(s.Required) > 0 || len(s.DependentRequired) > 0
}

func (s *Schema) addResultsAndError(result *EvaluationResult, results []*EvaluationResult, err *EvaluationError) {
	for _, res := range results {
		result.AddDetail(res)
	}
	if err != nil {
		result.AddError(err)
	}
}

func (s *Schema) addResultsAndErrors(result *EvaluationResult, results []*EvaluationResult, errors []*EvaluationError) {
	for _, res := range results {
		result.AddDetail(res)
	}
	s.addErrors(result, errors)
}

func (s *Schema) addErrors(result *EvaluationResult, errors []*EvaluationError) {
	for _, err := range errors {
		result.AddError(err)
	}
}

func (s *Schema) evaluateBoolean(instance any, evaluatedProps map[string]bool, evaluatedItems map[int]bool) *EvaluationError {
	if s.Boolean == nil {
		return nil
	}

	if *s.Boolean {
		switch v := instance.(type) {
		case map[string]any:
			for key := range v {
				evaluatedProps[key] = true
			}
		case []any:
			for index := range v {
				evaluatedItems[index] = true
			}
		}
		return nil
	}

	return NewEvaluationError("schema", "false_schema_mismatch", "No values are allowed because the schema is set to 'false'")
}

// convertStringMap converts a typed map[string]V to map[string]any.
func convertStringMap[V any](m map[string]V) map[string]any {
	converted := make(map[string]any, len(m))
	for k, v := range m {
		converted[k] = v
	}
	return converted
}

// evaluateObject groups the validation of all object-specific keywords.
func evaluateObject(schema *Schema, data any, evaluatedProps map[string]bool, evaluatedItems map[int]bool, dynamicScope *DynamicScope) ([]*EvaluationResult, []*EvaluationError) {
	// Fast path: Direct type assertions for common map types (5-10x faster than reflection)
	switch obj := data.(type) {
	case map[string]any:
		return evaluateObjectMap(schema, obj, evaluatedProps, evaluatedItems, dynamicScope)
	case map[string]string:
		return evaluateObjectMap(schema, convertStringMap(obj), evaluatedProps, evaluatedItems, dynamicScope)
	case map[string]int:
		return evaluateObjectMap(schema, convertStringMap(obj), evaluatedProps, evaluatedItems, dynamicScope)
	case map[string]int64:
		return evaluateObjectMap(schema, convertStringMap(obj), evaluatedProps, evaluatedItems, dynamicScope)
	case map[string]float64:
		return evaluateObjectMap(schema, convertStringMap(obj), evaluatedProps, evaluatedItems, dynamicScope)
	case map[string]bool:
		return evaluateObjectMap(schema, convertStringMap(obj), evaluatedProps, evaluatedItems, dynamicScope)
	}

	rv := reflect.ValueOf(data)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil, nil
		}
		rv = rv.Elem()
	}

	switch rv.Kind() {
	case reflect.Struct:
		return evaluateObjectStruct(schema, rv, evaluatedProps, evaluatedItems, dynamicScope)
	case reflect.Map:
		if rv.Type().Key().Kind() == reflect.String {
			return evaluateObjectReflectMap(schema, rv, evaluatedProps, evaluatedItems, dynamicScope)
		}
	default:
	}

	return nil, nil
}

// evaluateObjectMap handles validation for map[string]any (original implementation)
func evaluateObjectMap(schema *Schema, object map[string]any, evaluatedProps map[string]bool, evaluatedItems map[int]bool, dynamicScope *DynamicScope) ([]*EvaluationResult, []*EvaluationError) {
	var results []*EvaluationResult
	var errors []*EvaluationError
	appendEvaluation := func(moreResults []*EvaluationResult, err *EvaluationError) {
		results = append(results, moreResults...)
		if err != nil {
			errors = append(errors, err)
		}
	}

	if schema.Properties != nil {
		appendEvaluation(evaluateProperties(schema, object, evaluatedProps, evaluatedItems, dynamicScope))
	}
	if schema.PatternProperties != nil {
		appendEvaluation(evaluatePatternProperties(schema, object, evaluatedProps, evaluatedItems, dynamicScope))
	}
	if schema.AdditionalProperties != nil {
		appendEvaluation(evaluateAdditionalProperties(schema, object, evaluatedProps, evaluatedItems, dynamicScope))
	}
	if schema.PropertyNames != nil {
		appendEvaluation(evaluatePropertyNames(schema, object, evaluatedProps, evaluatedItems, dynamicScope))
	}

	if !schema.disableValidation {
		errors = append(errors, validateObjectConstraints(schema, object)...)
	}

	return results, errors
}

// validateObjectConstraints validates object-specific constraints.
func validateObjectConstraints(schema *Schema, object map[string]any) []*EvaluationError {
	var errors []*EvaluationError

	if schema.MaxProperties != nil {
		if err := evaluateMaxProperties(schema, object); err != nil {
			errors = append(errors, err)
		}
	}

	if schema.MinProperties != nil {
		if err := evaluateMinProperties(schema, object); err != nil {
			errors = append(errors, err)
		}
	}

	if len(schema.Required) > 0 {
		if err := evaluateRequired(schema, object); err != nil {
			errors = append(errors, err)
		}
	}

	if len(schema.DependentRequired) > 0 {
		if err := evaluateDependentRequired(schema, object); err != nil {
			errors = append(errors, err)
		}
	}

	return errors
}

// evaluateNumeric groups the validation of all numeric-specific keywords.
func evaluateNumeric(schema *Schema, data any) []*EvaluationError {
	if !schema.hasNumericValidation() {
		return nil
	}

	dataType := getDataType(data)
	if dataType != "number" && dataType != "integer" {
		return nil
	}

	value := NewRat(data)
	if value == nil {
		return []*EvaluationError{
			NewEvaluationError("type", "invalid_numeric", "Value is {received} but should be numeric", map[string]any{
				"actual_type": dataType,
			}),
		}
	}

	var errors []*EvaluationError

	// Collect all numeric validation errors
	// The big.Rat value is reused across all comparisons for efficiency
	if schema.MultipleOf != nil {
		if err := evaluateMultipleOf(schema, value); err != nil {
			errors = append(errors, err)
		}
	}

	if schema.Maximum != nil {
		if err := evaluateMaximum(schema, value); err != nil {
			errors = append(errors, err)
		}
	}

	if schema.ExclusiveMaximum != nil {
		if err := evaluateExclusiveMaximum(schema, value); err != nil {
			errors = append(errors, err)
		}
	}

	if schema.Minimum != nil {
		if err := evaluateMinimum(schema, value); err != nil {
			errors = append(errors, err)
		}
	}

	if schema.ExclusiveMinimum != nil {
		if err := evaluateExclusiveMinimum(schema, value); err != nil {
			errors = append(errors, err)
		}
	}

	return errors
}

// evaluateString groups the validation of all string-specific keywords.
func evaluateString(schema *Schema, data any) []*EvaluationError {
	value, ok := data.(string)
	if !ok {
		return nil
	}

	var errors []*EvaluationError

	// Collect all string validation errors
	if schema.MaxLength != nil {
		if err := evaluateMaxLength(schema, value); err != nil {
			errors = append(errors, err)
		}
	}

	if schema.MinLength != nil {
		if err := evaluateMinLength(schema, value); err != nil {
			errors = append(errors, err)
		}
	}

	if schema.Pattern != nil {
		if err := evaluatePattern(schema, value); err != nil {
			errors = append(errors, err)
		}
	}

	return errors
}

// evaluateArray groups the validation of all array-specific keywords.
func evaluateArray(schema *Schema, data any, evaluatedProps map[string]bool, evaluatedItems map[int]bool, dynamicScope *DynamicScope) ([]*EvaluationResult, []*EvaluationError) {
	items, ok := data.([]any)
	if !ok {
		return nil, nil
	}

	var results []*EvaluationResult
	var errors []*EvaluationError

	// Process array schema validations
	arrayValidations := []func(*Schema, []any, map[string]bool, map[int]bool, *DynamicScope) ([]*EvaluationResult, *EvaluationError){
		evaluatePrefixItems,
		evaluateItems,
		evaluateContains,
	}

	for _, validate := range arrayValidations {
		if res, err := validate(schema, items, evaluatedProps, evaluatedItems, dynamicScope); res != nil || err != nil {
			if res != nil {
				results = append(results, res...)
			}
			if err != nil {
				errors = append(errors, err)
			}
		}
	}

	if !schema.disableValidation {
		errors = append(errors, validateArrayConstraints(schema, items)...)
	}

	return results, errors
}

// validateArrayConstraints validates array-specific constraints.
func validateArrayConstraints(schema *Schema, items []any) []*EvaluationError {
	var errors []*EvaluationError

	if schema.MaxItems != nil {
		if err := evaluateMaxItems(schema, items); err != nil {
			errors = append(errors, err)
		}
	}

	if schema.MinItems != nil {
		if err := evaluateMinItems(schema, items); err != nil {
			errors = append(errors, err)
		}
	}

	if schema.UniqueItems != nil && *schema.UniqueItems {
		if err := evaluateUniqueItems(schema, items); err != nil {
			errors = append(errors, err)
		}
	}

	return errors
}

// DynamicScope struct defines a stack specifically for handling Schema types.
type DynamicScope struct {
	schemas      []*Schema // Slice storing pointers to Schema
	instanceKeys []evaluationInstanceKey
}

// NewDynamicScope creates and returns a new empty DynamicScope.
func NewDynamicScope() *DynamicScope {
	return &DynamicScope{
		schemas:      make([]*Schema, 0),
		instanceKeys: make([]evaluationInstanceKey, 0),
	}
}

// Push adds a Schema to the dynamic scope.
func (ds *DynamicScope) Push(schema *Schema, instance ...any) {
	ds.schemas = append(ds.schemas, schema)
	if len(instance) > 0 {
		ds.instanceKeys = append(ds.instanceKeys, newEvaluationInstanceKey(instance[0]))
		return
	}
	ds.instanceKeys = append(ds.instanceKeys, evaluationInstanceKey{})
}

// Pop removes and returns the top Schema from the dynamic scope.
func (ds *DynamicScope) Pop() *Schema {
	if len(ds.schemas) == 0 {
		return nil
	}
	lastIndex := len(ds.schemas) - 1
	schema := ds.schemas[lastIndex]
	ds.schemas = ds.schemas[:lastIndex]
	ds.instanceKeys = ds.instanceKeys[:lastIndex]
	return schema
}

// Peek returns the top Schema without removing it.
func (ds *DynamicScope) Peek() *Schema {
	if len(ds.schemas) == 0 {
		return nil
	}
	return ds.schemas[len(ds.schemas)-1]
}

// IsEmpty checks if the dynamic scope is empty.
func (ds *DynamicScope) IsEmpty() bool {
	return len(ds.schemas) == 0
}

// Size returns the number of Schemas in the dynamic scope.
func (ds *DynamicScope) Size() int {
	return len(ds.schemas)
}

// LookupDynamicAnchor searches for a dynamic anchor in the dynamic scope.
func (ds *DynamicScope) LookupDynamicAnchor(anchor string) *Schema {
	// The outermost schema resource that defines the anchor wins. A $ref to
	// "other#/$defs/x" enters the "other" resource even though its root is not
	// evaluated, so check the resource of each scope entry.
	for _, schema := range ds.schemas {
		if target := schema.scopeSchema().dynamicAnchors[anchor]; target != nil {
			return target
		}
	}

	return nil
}

// Contains checks if a schema is already in the dynamic scope (circular reference detection).
func (ds *DynamicScope) Contains(schema *Schema) bool {
	return slices.Contains(ds.schemas, schema)
}

// ContainsEvaluation reports whether the exact schema is already being applied
// to the same instance value. Recursive schemas are valid over finite JSON
// trees; only the same schema/data pair needs a cycle break.
func (ds *DynamicScope) ContainsEvaluation(schema *Schema, instance any) bool {
	key := newEvaluationInstanceKey(instance)
	for i, activeSchema := range ds.schemas {
		if activeSchema == schema && ds.instanceKeys[i] == key {
			return true
		}
	}
	return false
}

type evaluationInstanceKey struct {
	typeName string
	kind     reflect.Kind
	pointer  uintptr
	value    string
}

func newEvaluationInstanceKey(instance any) evaluationInstanceKey {
	if instance == nil {
		return evaluationInstanceKey{value: "<nil>"}
	}

	rv := reflect.ValueOf(instance)
	key := evaluationInstanceKey{
		typeName: rv.Type().String(),
		kind:     rv.Kind(),
	}

	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		key.pointer = rv.Pointer()
	default:
		key.value = fmt.Sprintf("%#v", instance)
	}

	return key
}

func convertToByteSlice(v any) ([]byte, bool) {
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Slice && rv.Type().Elem().Kind() == reflect.Uint8 {
		return rv.Bytes(), true
	}
	return nil, false
}

// processObjectValidationWithoutRefs validates object constraints without following schema references
func (s *Schema) processObjectValidationWithoutRefs(instance any, result *EvaluationResult, evaluatedProps map[string]bool) {
	// Fast path: direct map[string]any type
	if object, ok := instance.(map[string]any); ok {
		errors := validateObjectConstraints(s, object)
		s.addErrors(result, errors)
		s.handleAdditionalPropertiesForCircular(object, result, evaluatedProps)
		return
	}

	// For struct types, validate basic constraints
	rv := reflect.ValueOf(instance)
	for rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return
		}
		rv = rv.Elem()
	}

	if rv.Kind() != reflect.Struct {
		return
	}

	// Convert struct to map for constraint validation
	objectMap := make(map[string]any, rv.NumField())
	for field, fieldValue := range rv.Fields() {
		if !field.IsExported() || !fieldValue.CanInterface() {
			continue
		}
		objectMap[field.Name] = fieldValue.Interface()
		evaluatedProps[field.Name] = true
	}

	errors := validateObjectConstraints(s, objectMap)
	if !s.disableValidation {
		s.addErrors(result, errors)
	}
	s.handleAdditionalPropertiesForCircular(objectMap, result, evaluatedProps)
}

// handleAdditionalPropertiesForCircular handles additionalProperties validation for circular references
func (s *Schema) handleAdditionalPropertiesForCircular(object map[string]any, result *EvaluationResult, evaluatedProps map[string]bool) {
	if s.AdditionalProperties == nil {
		for key := range object {
			evaluatedProps[key] = true
		}
		return
	}

	s.checkAdditionalPropertiesForCircular(object, result, evaluatedProps)
}

// processArrayValidationWithoutRefs validates array constraints without following item schema references
func (s *Schema) processArrayValidationWithoutRefs(instance any, result *EvaluationResult, evaluatedItems map[int]bool) {
	items, ok := instance.([]any)
	if !ok {
		return
	}

	errors := validateArrayConstraints(s, items)
	if !s.disableValidation {
		s.addErrors(result, errors)
	}

	for i := range items {
		evaluatedItems[i] = true
	}
}

// checkAdditionalPropertiesForCircular validates additionalProperties constraint for circular references
func (s *Schema) checkAdditionalPropertiesForCircular(object map[string]any, result *EvaluationResult, evaluatedProps map[string]bool) {
	if s.AdditionalProperties.Boolean != nil && !*s.AdditionalProperties.Boolean {
		allowedProps := make(map[string]bool)
		if s.Properties != nil {
			for prop := range *s.Properties {
				allowedProps[prop] = true
			}
		}

		for prop := range object {
			if allowedProps[prop] {
				evaluatedProps[prop] = true
			} else {
				result.AddError(NewEvaluationError("additionalProperties", "additional_property_false",
					"Additional property '{property}' not allowed", map[string]any{
						"property": prop,
					}))
			}
		}
		return
	}

	for key := range object {
		evaluatedProps[key] = true
	}
}
