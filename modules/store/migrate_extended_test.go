//go:build extended

package store

import "testing"

func TestOpenMigratesFromHistoricalIntermediateVersions(t *testing.T) {
	t.Parallel()
	versions := make([]int, 0, currentSchemaVersion-3)
	for start := 2; start < currentSchemaVersion-1; start++ {
		versions = append(versions, start)
	}
	assertOpenMigratesFromVersions(t, versions)
}
