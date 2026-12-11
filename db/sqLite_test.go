package db

import "testing"

// A database made from nothing must reach the newest schema: the base tables and the migrations may not both add a
// column, which once stopped every fresh database (and so every backtest) at migration 7.
func TestInMemoryDatabaseReachesTheNewestSchema(t *testing.T) {
	if err := InitInMemory(); err != nil {
		t.Fatal(err)
	}
	version, err := GetVersionDB(SQLiteDB.DB)
	if err != nil {
		t.Fatal(err)
	}
	if version != dbVersion {
		t.Fatalf("schema version %d, want %d", version, dbVersion)
	}
}
