package tests

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"encoding/json/v2"

	"github.com/kaptinlin/jsonschema"
)

// Use snapshots of the official meta-schemas so suite results never depend
// on json-schema.org availability. Localhost references still use HTTP.
func newSuiteCompiler() *jsonschema.Compiler {
	compiler := jsonschema.NewCompiler()
	files := os.DirFS("testdata/metaschemas")
	for _, scheme := range []string{"http", "https"} {
		load := compiler.Loaders[scheme]
		compiler.RegisterLoader(scheme, func(uri string) (io.ReadCloser, error) {
			if name, ok := strings.CutPrefix(uri, scheme+"://json-schema.org/"); ok {
				return files.Open(name + ".json")
			}
			return load(uri)
		})
	}
	return compiler
}

// startTestServer starts an HTTP server for serving remote schemas.
func startTestServer() *http.Server {
	server := &http.Server{
		Addr:              ":1234",
		Handler:           http.FileServer(http.Dir("../testdata/JSON-Schema-Test-Suite/remotes")),
		ReadHeaderTimeout: 1 * time.Second,
	}

	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Failed to start server: %v", err)
		}
	}()

	// Give the server a moment to start
	time.Sleep(100 * time.Millisecond)
	return server
}

// stopTestServer stops the given HTTP server.
func stopTestServer(server *http.Server) {
	if err := server.Shutdown(context.Background()); err != nil {
		log.Fatalf("Failed to shutdown server: %v", err)
	}
}

func contentValidationExclusions() []string {
	return []string{
		"validation of string-encoded content based on media type/an invalid JSON document; validates true",
		"validation of binary string-encoding/an invalid base64 string (% is not a valid character); validates true",
		"validation of binary-encoded media type documents/a validly-encoded invalid JSON document; validates true",
		"validation of binary-encoded media type documents/an invalid base64 string that is valid JSON; validates true",
		"validation of binary-encoded media type documents with schema/an invalid base64-encoded JSON document; validates true",
		"validation of binary-encoded media type documents with schema/an empty object as a base64-encoded JSON document; validates true",
		"validation of binary-encoded media type documents with schema/an empty array as a base64-encoded JSON document",
		"validation of binary-encoded media type documents with schema/a validly-encoded invalid JSON document; validates true",
		"validation of binary-encoded media type documents with schema/an invalid base64 string that is valid JSON; validates true",
	}
}

func schemaMetaValidationExclusions() []string {
	return []string{
		"validate definition against metaschema/invalid definition schema",
	}
}

func compileTestSuiteRemotes(t *testing.T, compiler *jsonschema.Compiler, draft string, names ...string) {
	t.Helper()
	for _, name := range names {
		path := filepath.Join("..", "testdata", "JSON-Schema-Test-Suite", "remotes", draft, name)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("Failed to read remote schema %s: %v", name, err)
		}
		if _, err := compiler.Compile(data); err != nil {
			t.Fatalf("Failed to compile remote schema %s: %v", name, err)
		}
	}
}

// TestJSONSchemaTestSuiteWithFilePath runs schema validation tests from a JSON file against the ForTestSuiteschema implementation.
func testJSONSchemaTestSuiteWithFilePath(t *testing.T, filePath string, exclusions ...string) {
	testJSONSchemaTestSuiteWithCompiler(t, filePath, nil, exclusions...)
}

func testJSONSchemaTestSuiteWithCompiler(
	t *testing.T,
	filePath string,
	configure func(*jsonschema.Compiler),
	exclusions ...string,
) {
	t.Helper()

	// Start the server
	server := startTestServer()
	defer stopTestServer(server)

	// Read the JSON file containing the test definitions.
	data, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("Failed to read test file: %s", err)
	}

	type Test struct {
		Description string `json:"description"`
		Data        any    `json:"data"`
		Valid       bool   `json:"valid"`
	}
	type TestCase struct {
		Description string `json:"description"`
		SchemaData  any    `json:"schema"`
		Tests       []Test `json:"tests"`
	}
	var testCases []TestCase

	// Unmarshal the JSON into the test cases struct.
	if err := json.Unmarshal(data, &testCases); err != nil {
		t.Fatalf("Failed to unmarshal test cases: %v", err)
	}

	exclusionMap := make(map[string]bool)
	for _, exc := range exclusions {
		exclusionMap[exc] = true
	}

	// Run each test case.
	for _, tc := range testCases {
		t.Run(tc.Description, func(t *testing.T) {
			if exclusionMap[tc.Description] {
				t.Skip("Skipping test case due to exclusion settings.")
			}

			// Convert schema data into JSON bytes and compile it into a Schema object.
			schemaJSON, err := json.Marshal(tc.SchemaData)
			if err != nil {
				t.Fatalf("Failed to marshal schema data: %v", err)
			}

			// Initialize the compiler with necessary configurations.
			compiler := newSuiteCompiler()
			if configure != nil {
				configure(compiler)
			}

			// Assert format only for files inside optional/format/. The sibling
			// optional/format-assertion.json selects assertion through its dialect.
			if strings.Contains(filepath.ToSlash(filePath), "/optional/format/") {
				compiler.SetAssertFormat(true)
			}

			schema, err := compiler.Compile(schemaJSON)
			if err != nil {
				t.Fatalf("Failed to compile schema: %v", err)
			}

			for _, test := range tc.Tests {
				if exclusionMap[tc.Description+"/"+test.Description] {
					t.Run(test.Description, func(t *testing.T) {
						t.Skip("Skipping test due to nested exclusion settings.")
					})
					continue
				}
				t.Run(test.Description, func(t *testing.T) {
					// Evaluate the data against the schema.
					result := schema.Validate(test.Data)

					// Check if the test should pass or fail.
					if test.Valid {
						if !result.IsValid() {
							t.Errorf("Expected data to be valid, but got error: %v", result.ToList())
						}
					} else {
						if result.IsValid() {
							t.Error("Expected data to be invalid, but got no error")
						}
					}
				})
			}
		})
	}
}
