package db

import (
	"os"
	"testing"
	"time"
)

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

func TestPureGoSQLiteRoundTripOperations(t *testing.T) {
	if err := InitInMemory(); err != nil {
		t.Fatal(err)
	}

	if err := SQLiteDB.LogTrade("BTCUSDC", "BUY", 0.01, 60000); err != nil {
		t.Fatalf("LogTrade: %v", err)
	}
	if err := SQLiteDB.LogActiveTrade("BTCUSDC", 60000, 0.01, 12345, 50, 1.2, 60, 58000, 59500, 61000, 55, 20, 59800, 59200); err != nil {
		t.Fatalf("LogActiveTrade: %v", err)
	}

	active, err := SQLiteDB.GetActiveTrade("BTCUSDC")
	if err != nil || active == nil {
		t.Fatalf("GetActiveTrade: active=%+v err=%v", active, err)
	}
	if active.GetOrderID() != 12345 || active.BuyPrice != 60000 {
		t.Fatalf("unexpected active trade: %+v", active)
	}

	list, err := SQLiteDB.GetActiveTrades("BTCUSDC")
	if err != nil || len(list) != 1 {
		t.Fatalf("GetActiveTrades: len=%d err=%v", len(list), err)
	}

	if err := SQLiteDB.LogCompletedTrade("BTCUSDC", 60000, 62000, 0.01, 20.0, 50, 1.2, 60, 58000, 59500, 61000, 55, 20, 59800, 59200, time.Now().Unix(), 12346); err != nil {
		t.Fatalf("LogCompletedTrade: %v", err)
	}
	if err := SQLiteDB.SetUpdateAth("BTCUSDC", 62500); err != nil {
		t.Fatalf("SetUpdateAth: %v", err)
	}
	ath, err := SQLiteDB.GetAth("BTCUSDC")
	if err != nil || ath != 62500 {
		t.Fatalf("GetAth: got %v err=%v", ath, err)
	}
	if err := SQLiteDB.RemoveActiveTrade(active.ID); err != nil {
		t.Fatalf("RemoveActiveTrade: %v", err)
	}
	cnt, err := SQLiteDB.GetActiveTradesCount()
	if err != nil || cnt != 0 {
		t.Fatalf("GetActiveTradesCount: got %d err=%v", cnt, err)
	}
}

func TestPureGoSQLiteFileWAL(t *testing.T) {
	t.Setenv("DOCKER_ENV", "")
	tmpDir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	if err := InitDB(); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	defer SQLiteDB.DB.Close()

	var mode string
	if err := SQLiteDB.DB.QueryRow("PRAGMA journal_mode=WAL;").Scan(&mode); err != nil {
		t.Fatalf("PRAGMA journal_mode=WAL: %v", err)
	}
	if err := SQLiteDB.LogTrade("ETHUSDC", "BUY", 0.1, 2500); err != nil {
		t.Fatalf("LogTrade on WAL file: %v", err)
	}
	if err := SQLiteDB.RenameAllSymbolsUSDTtoUSDC(); err != nil {
		t.Fatalf("RenameAllSymbolsUSDTtoUSDC: %v", err)
	}
}
