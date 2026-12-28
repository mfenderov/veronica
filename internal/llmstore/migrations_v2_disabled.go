//go:build no_llm_v2

package llmstore

// v2Migrations returns no migrations when built with the no_llm_v2 tag. This
// tag builds a schema-v1 binary for the Slice 5 overlapping-migration e2e;
// production builds include migration v2.
func v2Migrations() []migration {
	return nil
}
