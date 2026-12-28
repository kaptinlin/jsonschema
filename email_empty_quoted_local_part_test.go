package jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEmailAcceptsEmptyQuotedLocalPart(t *testing.T) {
	emptyQuoted := "\"\""
	for _, s := range []string{emptyQuoted + "@iana.org", emptyQuoted + "@[127.0.0.1]", emptyQuoted + "@[IPv6:::1]"} {
		assert.True(t, IsEmail(s), "%q", s)
		assert.True(t, IsIDNEmail(s), "%q", s)
	}
	for _, s := range []string{emptyQuoted + "@-bad.com", emptyQuoted + " @iana.org"} {
		assert.False(t, IsEmail(s), "%q", s)
		assert.False(t, IsIDNEmail(s), "%q", s)
	}
}
