//go:build !no_llm_v2

package llmstore

const migrationV2 = `
CREATE TABLE IF NOT EXISTS provider_metadata (
    provider TEXT PRIMARY KEY,
    display_name TEXT NOT NULL DEFAULT '',
    notes TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);
`

func v2Migrations() []migration {
	return []migration{{Version: 2, SQL: migrationV2}}
}
