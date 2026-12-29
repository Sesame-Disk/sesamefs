package db

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLibraryIDChunksSortsDeduplicatesAndBounds(t *testing.T) {
	assert.Empty(t, LibraryIDChunks(nil))
	assert.Equal(t, [][]string{{"a", "b", "c"}}, LibraryIDChunks([]string{"c", "a", "b", "a"}))

	var ids []string
	for i := 2*libraryIDChunkSize + 1; i > 0; i-- {
		ids = append(ids, fmt.Sprintf("%04d", i))
	}
	first := ids[0]
	chunks := LibraryIDChunks(ids)
	require.Len(t, chunks, 3)
	var all []string
	for _, chunk := range chunks {
		assert.LessOrEqual(t, len(chunk), libraryIDChunkSize)
		all = append(all, chunk...)
	}
	assert.Len(t, all, len(ids))
	assert.IsIncreasing(t, all)
	assert.Equal(t, first, ids[0], "the caller's slice must not be reordered")
}

// Cassandra keeps one Paxos state per partition: the whole partition key of
// libraries must name one library, or HEAD publications of different libraries
// contend again.
func TestInitialSchemaPartitionsLibrariesPerLibrary(t *testing.T) {
	raw, err := migrationsFS.ReadFile("migrations/001_initial_schema.cql")
	require.NoError(t, err)
	table := regexp.MustCompile(`(?s)CREATE TABLE IF NOT EXISTS libraries \(.*?\n\);`).FindString(strings.ReplaceAll(string(raw), "\r\n", "\n"))
	require.NotEmpty(t, table)
	assert.Contains(t, table, "PRIMARY KEY ((org_id, library_id))")
}
