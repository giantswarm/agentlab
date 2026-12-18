package lab

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func testInventory() *Inventory {
	return &Inventory{
		Databases: map[string]map[string]*TableInventory{
			"kagent_v2": {
				"kagent.session": {Count: 2, Columns: "id:text,name:text", Key: "id", Rows: map[string]string{"a": "h1", "b": "h2"}},
			},
			substrateRelease: {
				"public.leases": {Count: 3, Columns: "id:text", Key: "id", Volatile: true},
			},
		},
		Objects:   []ObjectInventory{{APIVersion: "api.kagent.dev/v1alpha3", Kind: seedKindAgent, Namespace: kagentNamespace, Name: "seed-kagent", UID: "u1", SpecHash: "s1"}},
		Files:     map[string]string{"node:/var/lib/ate/actors/x/data/f": "f1"},
		Snapshots: map[string]string{"kagent/s1": "e1 10"},
	}
}

func TestCompareInventoriesSame(t *testing.T) {
	require.Empty(t, compareInventories(testInventory(), testInventory()))
}

// TestCompareInventoriesDifferences: every kind of difference is a DIFF;
// extra rows and volatile tables are not.
func TestCompareInventoriesDifferences(t *testing.T) {
	after := testInventory()
	session := after.Databases["kagent_v2"]["kagent.session"]
	session.Rows["a"] = "changed"
	delete(session.Rows, "b")
	session.Rows["c"], session.Rows["d"] = "h3", "h4"
	after.Databases["substrate"]["public.leases"].Count = 7
	after.Objects[0].SpecHash = "s2"
	after.Files = map[string]string{}
	after.Snapshots["kagent/s1"] = "e2 10"

	got := compareInventories(testInventory(), after)
	require.Equal(t, []string{
		"DIFF: table kagent_v2.kagent.session changed the row a",
		"DIFF: table kagent_v2.kagent.session lost the row b",
		"INFO: table kagent_v2.kagent.session holds 1 rows more than before",
		"DIFF: object api.kagent.dev/Agent/kagent/seed-kagent spec changed: compare  with ",
		"DIFF: file node:/var/lib/ate/actors/x/data/f is gone",
		"DIFF: snapshot object kagent/s1 changed",
	}, got)
	require.Equal(t, 5, countFindings(got))
}

// TestCompareInventoriesSchemaChange: a table whose columns changed is a
// finding of its own and is compared by key, never passed silently.
func TestCompareInventoriesSchemaChange(t *testing.T) {
	after := testInventory()
	session := after.Databases["kagent_v2"]["kagent.session"]
	session.Columns = "id:text,name:text,extra:text"
	session.Rows = map[string]string{"a": "h9", "b": "h9"}

	got := compareInventories(testInventory(), after)
	require.Equal(t, []string{"DIFF: table kagent_v2.kagent.session changed its columns (id:text,name:text -> id:text,name:text,extra:text): compared by key only"}, got)
}

// TestCompareInventoriesMappedTable: a renamed table is found through the
// mapping; a table gone and an object recreated or served under a new
// version are differences.
func TestCompareInventoriesMappedTable(t *testing.T) {
	tableMapping["kagent_v2.kagent.session"] = "kagent_v3.kagent.sessions"
	t.Cleanup(func() { delete(tableMapping, "kagent_v2.kagent.session") })
	after := testInventory()
	after.Databases["kagent_v3"] = map[string]*TableInventory{"kagent.sessions": after.Databases["kagent_v2"]["kagent.session"]}
	delete(after.Databases, "kagent_v2")
	after.Objects[0].APIVersion = "api.kagent.dev/v1"
	after.Objects[0].SpecHash = "s9"
	require.Equal(t, []string{
		"DIFF: object api.kagent.dev/Agent/kagent/seed-kagent spec differs, served as api.kagent.dev/v1 now (was api.kagent.dev/v1alpha3): compare  with ",
	}, compareInventories(testInventory(), after))

	after.Objects[0].UID = "u2"
	require.Contains(t, compareInventories(testInventory(), after), "DIFF: object api.kagent.dev/Agent/kagent/seed-kagent was recreated (uid u1 -> u2)")
	delete(after.Databases, "kagent_v3")
	require.Contains(t, compareInventories(testInventory(), after), "DIFF: table kagent_v2.kagent.session is gone")
}
