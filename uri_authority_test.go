package jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestURIAuthorityRejectsMultipleAtSigns(t *testing.T) {
	for _, s := range []string{"//a@b@example.com/", "http://a@b@example.com/", "//@@/"} {
		assert.False(t, IsURI(s), "%q", s)
		assert.False(t, IsURIReference(s), "%q", s)
		assert.False(t, IsIRI(s), "%q", s)
		assert.False(t, IsIRIReference(s), "%q", s)
	}
	for _, s := range []string{
		"//user@example.com/",
		"http://user:pass@example.com/",
		"http://example.com/a@b",
		"mailto:John.Doe@example.com",
		"http://-.~_!$&'()*+,;=:%40:80%2f::::::@example.com",
	} {
		assert.True(t, IsURIReference(s), "%q", s)
	}
}
